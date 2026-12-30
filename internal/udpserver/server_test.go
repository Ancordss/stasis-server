package udpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"testing"
	"time"

	"stasis.local/server/internal/capture"
	"stasis.local/server/internal/session"
	"stasis.local/server/internal/store"
	"stasis.local/server/internal/transport"
)

func TestNewValidation(t *testing.T) {
	fs := newFakeSessions()

	if _, err := New(Config{}, nil); err == nil {
		t.Fatal("New accepted nil Sessions")
	}

	srv, err := New(Config{}, fs)
	if err != nil {
		t.Fatalf("New with defaults: %v", err)
	}
	if srv.cfg.Bind != defaultBind {
		t.Errorf("default bind = %q, want %q", srv.cfg.Bind, defaultBind)
	}
	if srv.cfg.MaxDatagramBytes != defaultMaxDatagram {
		t.Errorf("default max datagram = %d, want %d", srv.cfg.MaxDatagramBytes, defaultMaxDatagram)
	}

	badBinds := []string{"   ", "not-a-host-port", "127.0.0.1:0", "127.0.0.1:70000", "127.0.0.1:-1", "127.0.0.1:notaport"}
	for _, bind := range badBinds {
		if _, err := New(Config{Bind: bind}, fs); err == nil {
			t.Errorf("New accepted invalid bind %q", bind)
		}
	}

	for _, max := range []int{-10, 1097, 1201, 9000} {
		if _, err := New(Config{MaxDatagramBytes: max}, fs); err == nil {
			t.Errorf("New accepted invalid MaxDatagramBytes %d", max)
		}
	}
	for _, max := range []int{1098, 1150, 1200} {
		if _, err := New(Config{MaxDatagramBytes: max}, fs); err != nil {
			t.Errorf("New rejected valid MaxDatagramBytes %d: %v", max, err)
		}
	}

	var raw [16]byte
	for i := range raw {
		raw[i] = byte(i)
	}
	id := formatSessionID(raw)
	const wantID = "00010203-0405-0607-0809-0a0b0c0d0e0f"
	if id != wantID {
		t.Errorf("formatSessionID = %q, want %q", id, wantID)
	}
	parsed, err := transport.SessionIDFromString(id)
	if err != nil || parsed != raw {
		t.Errorf("SessionIDFromString roundtrip = %x, %v; want %x", parsed, err, raw)
	}
}

func TestStartCloseLifecycle(t *testing.T) {
	fs := newFakeSessions()
	fx := fixtureFor(t, fs, testSessionID1, store.SessionStateActive)
	srv, addr := startTestServer(t, fs)

	if srv.LocalAddr() == nil {
		t.Fatal("LocalAddr nil after Start")
	}
	if err := srv.Start(context.Background()); err == nil {
		t.Fatal("second Start unexpectedly succeeded")
	}

	conn := connectUDP(t, addr)
	_ = handshake(t, conn, fx, fx.secret, testNonce(1))
	waitFor(t, "subscription", func() bool { return fs.SubCount(fx.id) == 1 })
	waitFor(t, "peer registered", func() bool { return serverHasPeer(srv, fx.id) })
	if fs.UnsubCount(fx.id) != 0 {
		t.Fatalf("unsub called before Close: %d", fs.UnsubCount(fx.id))
	}

	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if fs.UnsubCount(fx.id) != 1 {
		t.Fatalf("unsub calls after Close = %d, want 1", fs.UnsubCount(fx.id))
	}
	if fs.SubUnsubCalls(fx.id, 0) != 1 {
		t.Fatalf("subscription unsub calls = %d, want 1", fs.SubUnsubCalls(fx.id, 0))
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if fs.UnsubCount(fx.id) != 1 {
		t.Fatalf("unsub calls after second Close = %d, want 1", fs.UnsubCount(fx.id))
	}
	if err := srv.Start(context.Background()); err == nil {
		t.Fatal("Start after Close unexpectedly succeeded")
	}

	beforeStart, err := New(Config{Bind: fmt.Sprintf("127.0.0.1:%d", freeUDPPort(t))}, fs)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if beforeStart.LocalAddr() != nil {
		t.Fatalf("LocalAddr before Start = %v, want nil", beforeStart.LocalAddr())
	}
	if err := beforeStart.Close(); err != nil {
		t.Fatalf("Close before Start: %v", err)
	}
	if err := beforeStart.Start(context.Background()); err == nil {
		t.Fatal("Start after Close-before-Start unexpectedly succeeded")
	}
}

func TestHandshakeAccept(t *testing.T) {
	fs := newFakeSessions()
	fx := fixtureFor(t, fs, testSessionID1, store.SessionStateActive)
	srv, addr := startTestServer(t, fs)

	conn := connectUDP(t, addr)
	// Prior garbage must not bring down the server.
	for _, junk := range [][]byte{
		[]byte("junk"),
		make([]byte, transport.HeaderSize),
		{transport.Magic, 9, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
	} {
		if _, err := conn.Write(junk); err != nil {
			t.Fatalf("write junk: %v", err)
		}
	}

	_ = handshake(t, conn, fx, fx.secret, testNonce(1))
	if got := fs.NoteCount(fx.id); got != 1 {
		t.Fatalf("NoteActivity calls = %d, want 1", got)
	}
	waitFor(t, "subscription", func() bool { return fs.SubCount(fx.id) == 1 })
	waitFor(t, "peer registered", func() bool { return serverHasPeer(srv, fx.id) })

	// A suspended session can also do HELLO (resumes within grace).
	fx2 := fixtureFor(t, fs, testSessionID2, store.SessionStateSuspended)
	conn2 := connectUDP(t, addr)
	_ = handshake(t, conn2, fx2, fx2.secret, testNonce(2))
	if got := fs.NoteCount(fx2.id); got != 1 {
		t.Fatalf("suspended session NoteActivity calls = %d, want 1", got)
	}
	waitFor(t, "suspended peer registered", func() bool { return serverHasPeer(srv, fx2.id) })
}

func TestHandshakeRejects(t *testing.T) {
	t.Run("wrong secret", func(t *testing.T) {
		fs := newFakeSessions()
		fx := fixtureFor(t, fs, testSessionID1, store.SessionStateActive)
		_, addr := startTestServer(t, fs)
		conn := connectUDP(t, addr)
		wrong := make([]byte, sessionSecretSize)
		for i := range wrong {
			wrong[i] = 0x99
		}
		sendHello(t, conn, fx, wrong, testNonce(1))
		expectNoPacket(t, conn, 150*time.Millisecond)
		if fs.NoteAttempts() != 0 {
			t.Fatalf("NoteActivity called %d times for bad HELLO", fs.NoteAttempts())
		}
		if fs.SubCount(fx.id) != 0 {
			t.Fatalf("subscribed on bad HELLO")
		}
	})

	t.Run("unknown session", func(t *testing.T) {
		fs := newFakeSessions()
		fx := fixtureFor(t, fs, testSessionID1, "")
		_, addr := startTestServer(t, fs)
		conn := connectUDP(t, addr)
		sendHello(t, conn, fx, fx.secret, testNonce(1))
		expectNoPacket(t, conn, 150*time.Millisecond)
		if fs.NoteAttempts() != 0 || fs.SubCount(fx.id) != 0 {
			t.Fatalf("unknown session produced activity=%d subs=%d", fs.NoteAttempts(), fs.SubCount(fx.id))
		}
	})

	for _, state := range []string{store.SessionStateClosed, store.SessionStatePreparing} {
		t.Run(state, func(t *testing.T) {
			fs := newFakeSessions()
			fx := fixtureFor(t, fs, testSessionID1, state)
			_, addr := startTestServer(t, fs)
			conn := connectUDP(t, addr)
			sendHello(t, conn, fx, fx.secret, testNonce(1))
			expectNoPacket(t, conn, 150*time.Millisecond)
			if fs.NoteAttempts() != 0 || fs.SubCount(fx.id) != 0 {
				t.Fatalf("state %s produced activity=%d subs=%d", state, fs.NoteAttempts(), fs.SubCount(fx.id))
			}
		})
	}

	t.Run("invalid stored secret", func(t *testing.T) {
		fs := newFakeSessions()
		fx := fixtureFor(t, fs, testSessionID1, "")
		fs.AddSession(store.Session{
			ID:     fx.id,
			State:  store.SessionStateActive,
			Secret: base64.RawURLEncoding.EncodeToString([]byte("short-secret")),
		})
		_, addr := startTestServer(t, fs)
		conn := connectUDP(t, addr)
		sendHello(t, conn, fx, fx.secret, testNonce(1))
		expectNoPacket(t, conn, 150*time.Millisecond)
		if fs.NoteAttempts() != 0 || fs.SubCount(fx.id) != 0 {
			t.Fatalf("invalid stored secret produced activity=%d subs=%d", fs.NoteAttempts(), fs.SubCount(fx.id))
		}
	})

	t.Run("note activity error", func(t *testing.T) {
		fs := newFakeSessions()
		fx := fixtureFor(t, fs, testSessionID1, store.SessionStateActive)
		fs.SetNoteErr(errors.New("grace expired"))
		_, addr := startTestServer(t, fs)
		conn := connectUDP(t, addr)
		sendHello(t, conn, fx, fx.secret, testNonce(1))
		expectNoPacket(t, conn, 150*time.Millisecond)
		if fs.NoteAttempts() != 1 {
			t.Fatalf("NoteActivity attempts = %d, want 1", fs.NoteAttempts())
		}
		if fs.SubCount(fx.id) != 0 {
			t.Fatalf("subscribed despite NoteActivity error")
		}
	})
}

func TestSuspendAndClosedEventsRemovePeer(t *testing.T) {
	fs := newFakeSessions()
	fx := fixtureFor(t, fs, testSessionID1, store.SessionStateActive)
	srv, addr := startTestServer(t, fs)
	c := newTestClient(t, addr, fx, testNonce(1))

	waitFor(t, "subscription", func() bool { return fs.SubCount(fx.id) == 1 })
	waitFor(t, "peer registered", func() bool { return serverHasPeer(srv, fx.id) })
	sub0 := fs.Subscription(fx.id, 0)
	if sub0 == nil {
		t.Fatal("missing first subscription")
	}

	// An active event must not retire the peer.
	fs.Emit(fx.id, session.Event{Type: "state", State: store.SessionStateActive})
	time.Sleep(25 * time.Millisecond)
	if !serverHasPeer(srv, fx.id) || fs.UnsubCount(fx.id) != 0 {
		t.Fatalf("active event removed peer or unsubscribed")
	}

	fs.Emit(fx.id, session.Event{Type: "state", State: store.SessionStateSuspended})
	waitFor(t, "suspended unsubscribe", func() bool { return fs.UnsubCount(fx.id) == 1 })
	waitFor(t, "suspended peer removal", func() bool { return !serverHasPeer(srv, fx.id) })
	waitFor(t, "first subscription unsub call", func() bool { return fs.SubUnsubCalls(fx.id, 0) == 1 })

	// After retiring the peer no media is sent and no inputs are applied.
	srv.HandleVideo(fx.id, capture.VideoFrame{PTSMicros: 10, Keyframe: true, Data: patternBytes(64)})
	expectNoPacket(t, c.conn, 120*time.Millisecond)
	notesBefore := fs.NoteCount(fx.id)
	c.sendInput(transport.Input{InputID: 1, Type: transport.InputTouchDown, PointerID: 0, XNorm: 100, YNorm: 100, Pressure: 100})
	expectNoPacket(t, c.conn, 150*time.Millisecond)
	if snap := fs.Snapshot(); len(snap.touches) != 0 {
		t.Fatalf("removed peer applied touch: %+v", snap.touches)
	}
	if fs.NoteCount(fx.id) != notesBefore {
		t.Fatalf("removed peer recorded activity")
	}

	// A new HELLO on the same connection registers a new peer.
	keys2 := handshake(t, c.conn, fx, fx.secret, testNonce(2))
	c.keys = keys2
	c.inputSeq = 0
	c.feedbackSeq = 0
	c.lastServerFeedbackSeq = 0
	waitFor(t, "second subscription", func() bool { return fs.SubCount(fx.id) == 2 })
	waitFor(t, "peer re-registered", func() bool { return serverHasPeer(srv, fx.id) })
	sub1 := fs.Subscription(fx.id, 1)
	if sub1 == nil {
		t.Fatal("missing second subscription")
	}
	replay := readVideoShards(t, c, 1)
	if replay[0].shard.FrameID != 1 || replay[0].pkt.Seq != 1 || !replay[0].shard.Keyframe {
		t.Fatalf("replayed keyframe frameID=%d seq=%d key=%v", replay[0].shard.FrameID, replay[0].pkt.Seq, replay[0].shard.Keyframe)
	}
	if got := reconstructFrame(t, replay, 64); string(got) != string(patternBytes(64)) {
		t.Fatalf("replayed keyframe payload mismatch")
	}
	c.sendInput(transport.Input{InputID: 1, Type: transport.InputText, Text: "alive"})
	if ack := c.readAck(); ack.InputID != 1 {
		t.Fatalf("ack input id = %d, want 1", ack.InputID)
	}

	fs.Emit(fx.id, session.Event{Type: "state", State: store.SessionStateClosed, Reason: "client_left"})
	waitFor(t, "closed unsubscribe", func() bool { return fs.UnsubCount(fx.id) == 2 })
	waitFor(t, "closed peer removal", func() bool { return !serverHasPeer(srv, fx.id) })
	waitFor(t, "second subscription unsub call", func() bool { return fs.SubUnsubCalls(fx.id, 1) == 1 })
	if fs.SubUnsubCalls(fx.id, 0) != 1 {
		t.Fatalf("first subscription unsub calls = %d, want 1", fs.SubUnsubCalls(fx.id, 0))
	}

	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if fs.UnsubCount(fx.id) != 2 {
		t.Fatalf("unsub calls after Close = %d, want 2", fs.UnsubCount(fx.id))
	}
}

func TestRehandshakeReplacesPeer(t *testing.T) {
	fs := newFakeSessions()
	fx := fixtureFor(t, fs, testSessionID1, store.SessionStateActive)
	srv, addr := startTestServer(t, fs)

	clientA := newTestClient(t, addr, fx, testNonce(1))
	waitFor(t, "first subscription", func() bool { return fs.SubCount(fx.id) == 1 })
	subA := fs.Subscription(fx.id, 0)
	if subA == nil {
		t.Fatal("missing old subscription")
	}

	data1 := patternBytes(100)
	srv.HandleVideo(fx.id, capture.VideoFrame{PTSMicros: 100, Keyframe: true, Data: data1})
	shardsA := readVideoShards(t, clientA, 1)
	if shardsA[0].shard.FrameID != 1 || shardsA[0].pkt.Seq != 1 {
		t.Fatalf("initial video frameID=%d seq=%d", shardsA[0].shard.FrameID, shardsA[0].pkt.Seq)
	}

	clientB := newTestClient(t, addr, fx, testNonce(2))
	waitFor(t, "second subscription", func() bool { return fs.SubCount(fx.id) == 2 })
	waitFor(t, "old attachment unsubscribed", func() bool { return fs.SubUnsubCalls(fx.id, 0) == 1 })
	waitFor(t, "peer exists after rehandshake", func() bool { return serverHasPeer(srv, fx.id) })
	if fs.UnsubCount(fx.id) != 1 {
		t.Fatalf("unsub calls after replacement = %d, want 1", fs.UnsubCount(fx.id))
	}
	replayB := readVideoShards(t, clientB, 1)
	if replayB[0].shard.FrameID != 1 || replayB[0].pkt.Seq != 1 || !replayB[0].shard.Keyframe {
		t.Fatalf("replayed keyframe frameID=%d seq=%d key=%v", replayB[0].shard.FrameID, replayB[0].pkt.Seq, replayB[0].shard.Keyframe)
	}
	if got := reconstructFrame(t, replayB, len(data1)); !bytes.Equal(got, data1) {
		t.Fatalf("replayed keyframe payload mismatch")
	}

	data2 := patternBytes(300)
	srv.HandleVideo(fx.id, capture.VideoFrame{PTSMicros: 200, Data: data2})
	shardsB := readVideoShards(t, clientB, 1)
	if shardsB[0].shard.FrameID != 2 {
		t.Fatalf("new peer frame ID = %d, want 2", shardsB[0].shard.FrameID)
	}
	if shardsB[0].pkt.Seq != 2 {
		t.Fatalf("new peer video seq = %d, want 2", shardsB[0].pkt.Seq)
	}
	if got := reconstructFrame(t, shardsB, len(data2)); !bytes.Equal(got, data2) {
		t.Fatalf("new peer reconstructed media mismatch")
	}
	expectNoPacket(t, clientA.conn, 120*time.Millisecond)

	// Input from the old client (old address and keys) is discarded.
	clientA.sendInput(transport.Input{InputID: 1, Type: transport.InputTouchDown, PointerID: 0, XNorm: 1, YNorm: 1, Pressure: 1})
	time.Sleep(60 * time.Millisecond)
	clientB.sendInput(transport.Input{InputID: 1, Type: transport.InputText, Text: "new-client"})
	if ack := clientB.readAck(); ack.InputID != 1 {
		t.Fatalf("new client ack id = %d, want 1", ack.InputID)
	}
	snap := fs.Snapshot()
	if len(snap.touches) != 0 {
		t.Fatalf("old client input applied: %+v", snap.touches)
	}
	if len(snap.texts) != 1 || snap.texts[0].text != "new-client" {
		t.Fatalf("text calls = %+v, want new-client", snap.texts)
	}

	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if fs.SubUnsubCalls(fx.id, 0) != 1 || fs.SubUnsubCalls(fx.id, 1) != 1 {
		t.Fatalf("unsub per subscription = %d, %d; want 1, 1", fs.SubUnsubCalls(fx.id, 0), fs.SubUnsubCalls(fx.id, 1))
	}
	if fs.UnsubCount(fx.id) != 2 {
		t.Fatalf("total unsub calls = %d, want 2", fs.UnsubCount(fx.id))
	}
}
