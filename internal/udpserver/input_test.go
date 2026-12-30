package udpserver

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"stasis.local/server/internal/capture"
	"stasis.local/server/internal/store"
	"stasis.local/server/internal/transport"
)

func rawTouchPayload(inputID uint32, typ, pointerID byte, xNorm, yNorm, pressure uint16) []byte {
	out := make([]byte, 14)
	binary.BigEndian.PutUint32(out[0:4], inputID)
	out[4] = typ
	out[5] = pointerID
	binary.BigEndian.PutUint16(out[8:10], xNorm)
	binary.BigEndian.PutUint16(out[10:12], yNorm)
	binary.BigEndian.PutUint16(out[12:14], pressure)
	return out
}

func countText(snap fakeSnapshot, text string) int {
	n := 0
	for _, tc := range snap.texts {
		if tc.text == text {
			n++
		}
	}
	return n
}

func TestInputDispatch(t *testing.T) {
	fs := newFakeSessions()
	fx := fixtureFor(t, fs, testSessionID1, store.SessionStateActive)
	srv, addr := startTestServer(t, fs)
	_ = srv
	c := newTestClient(t, addr, fx, testNonce(1))

	// Normalized TOUCH_DOWN, with ACK.
	c.sendInput(transport.Input{InputID: 1, Type: transport.InputTouchDown, PointerID: 2, XNorm: 65535, YNorm: 0, Pressure: 65535})
	if ack := c.readAck(); ack.InputID != 1 {
		t.Fatalf("touch down ack = %d, want 1", ack.InputID)
	}
	snap := fs.Snapshot()
	if len(snap.touches) != 1 {
		t.Fatalf("touches after down = %d, want 1", len(snap.touches))
	}
	tc := snap.touches[0]
	if tc.sessionID != fx.id || tc.action != capture.TouchDown || tc.pointerID != 2 {
		t.Fatalf("touch down call = %+v", tc)
	}
	approxEqual(t, "touch down x", tc.xNorm, 1.0)
	approxEqual(t, "touch down y", tc.yNorm, 0.0)
	approxEqual(t, "touch down pressure", tc.pressure, 1.0)

	// MOVE is not ACKed; an older move is ignored and a later UP serves as marker.
	c.sendInput(transport.Input{InputID: 10, Type: transport.InputTouchMove, PointerID: 2, XNorm: 32767, YNorm: 16384, Pressure: 3276})
	c.sendInput(transport.Input{InputID: 9, Type: transport.InputTouchMove, PointerID: 2, XNorm: 100, YNorm: 100, Pressure: 100})
	c.sendInput(transport.Input{InputID: 11, Type: transport.InputTouchUp, PointerID: 2, XNorm: 0, YNorm: 65535, Pressure: 0})
	if ack := c.readAck(); ack.InputID != 11 {
		t.Fatalf("after moves ack = %d, want 11", ack.InputID)
	}
	snap = fs.Snapshot()
	if len(snap.touches) != 3 {
		t.Fatalf("touches after move/up = %d, want 3 (old move ignored)", len(snap.touches))
	}
	moveCall := snap.touches[1]
	if moveCall.action != capture.TouchMove || moveCall.pointerID != 2 {
		t.Fatalf("move call = %+v", moveCall)
	}
	approxEqual(t, "move x", moveCall.xNorm, float64(32767)/65535)
	approxEqual(t, "move y", moveCall.yNorm, float64(16384)/65535)
	approxEqual(t, "move pressure", moveCall.pressure, float64(3276)/65535)
	upCall := snap.touches[2]
	if upCall.action != capture.TouchUp || upCall.pointerID != 2 {
		t.Fatalf("up call = %+v", upCall)
	}
	approxEqual(t, "up y", upCall.yNorm, 1.0)

	// TOUCH_CANCEL.
	c.sendInput(transport.Input{InputID: 12, Type: transport.InputTouchCancel, PointerID: 3, XNorm: 0, YNorm: 0, Pressure: 1234})
	if ack := c.readAck(); ack.InputID != 12 {
		t.Fatalf("touch cancel ack = %d, want 12", ack.InputID)
	}
	snap = fs.Snapshot()
	if len(snap.touches) != 4 || snap.touches[3].action != capture.TouchCancel || snap.touches[3].pointerID != 3 {
		t.Fatalf("touch cancel call = %+v", snap.touches)
	}

	// KEY down/up with repeat.
	c.sendInput(transport.Input{InputID: 20, Type: transport.InputKey, PointerID: 0xFF, Keycode: 29, KeyDown: true, Repeat: 0})
	if ack := c.readAck(); ack.InputID != 20 {
		t.Fatalf("key down ack = %d, want 20", ack.InputID)
	}
	c.sendInput(transport.Input{InputID: 21, Type: transport.InputKey, PointerID: 0xFF, Keycode: 29, KeyDown: false, Repeat: 7})
	if ack := c.readAck(); ack.InputID != 21 {
		t.Fatalf("key up ack = %d, want 21", ack.InputID)
	}
	snap = fs.Snapshot()
	if len(snap.keys) != 2 {
		t.Fatalf("key calls = %d, want 2", len(snap.keys))
	}
	if k := snap.keys[0]; k.keycode != 29 || !k.down || k.repeat != 0 || k.sessionID != fx.id {
		t.Fatalf("key down call = %+v", k)
	}
	if k := snap.keys[1]; k.keycode != 29 || k.down || k.repeat != 7 {
		t.Fatalf("key up call = %+v", k)
	}

	// Keycode > MaxInt32 is rejected without ACK or call.
	c.sendInput(transport.Input{InputID: 22, Type: transport.InputKey, PointerID: 0xFF, Keycode: 0x80000000, KeyDown: true})
	c.sendInput(transport.Input{InputID: 23, Type: transport.InputText, PointerID: 0xFF, Text: "marker-key"})
	if ack := c.readAck(); ack.InputID != 23 {
		t.Fatalf("after invalid keycode ack = %d, want 23", ack.InputID)
	}
	if snap = fs.Snapshot(); len(snap.keys) != 2 {
		t.Fatalf("invalid keycode applied: %+v", snap.keys)
	}

	// TEXT.
	c.sendInput(transport.Input{InputID: 30, Type: transport.InputText, PointerID: 0xFF, Text: "hola 👋"})
	if ack := c.readAck(); ack.InputID != 30 {
		t.Fatalf("text ack = %d, want 30", ack.InputID)
	}
	if snap = fs.Snapshot(); countText(snap, "hola 👋") != 1 {
		t.Fatalf("text calls = %+v", snap.texts)
	}

	// SCROLL normalizado.
	c.sendInput(transport.Input{InputID: 40, Type: transport.InputScroll, XNorm: 32767, YNorm: 65535, ScrollDX: -16384, ScrollDY: 32767})
	if ack := c.readAck(); ack.InputID != 40 {
		t.Fatalf("scroll ack = %d, want 40", ack.InputID)
	}
	snap = fs.Snapshot()
	if len(snap.scrolls) != 1 {
		t.Fatalf("scroll calls = %d, want 1", len(snap.scrolls))
	}
	sc := snap.scrolls[0]
	if sc.sessionID != fx.id {
		t.Fatalf("scroll session = %q", sc.sessionID)
	}
	approxEqual(t, "scroll x", sc.xNorm, float64(32767)/65535)
	approxEqual(t, "scroll y", sc.yNorm, 1.0)
	approxEqual(t, "scroll dx", sc.dxNorm, float64(-16384)/32767)
	approxEqual(t, "scroll dy", sc.dyNorm, 1.0)

	// Duplicate input (same input_id, different seq) applies once and ACKs twice.
	dup := transport.Input{InputID: 50, Type: transport.InputText, PointerID: 0xFF, Text: "dup"}
	c.sendInput(dup)
	if ack := c.readAck(); ack.InputID != 50 {
		t.Fatalf("dup first ack = %d, want 50", ack.InputID)
	}
	c.sendInput(dup)
	if ack := c.readAck(); ack.InputID != 50 {
		t.Fatalf("dup second ack = %d, want 50", ack.InputID)
	}
	snap = fs.Snapshot()
	if got := countText(snap, "dup"); got != 1 {
		t.Fatalf("duplicate input applied %d times, want 1", got)
	}

	// CLIPBOARD is ignored without ACK.
	c.sendInput(transport.Input{InputID: 60, Type: transport.InputClipboard, PointerID: 0xFF, Text: "clip"})
	c.sendInput(transport.Input{InputID: 61, Type: transport.InputText, PointerID: 0xFF, Text: "after-clip"})
	if ack := c.readAck(); ack.InputID != 61 {
		t.Fatalf("after clipboard ack = %d, want 61", ack.InputID)
	}
	snap = fs.Snapshot()
	if countText(snap, "clip") != 0 {
		t.Fatalf("clipboard was applied: %+v", snap.texts)
	}
	if countText(snap, "after-clip") != 1 {
		t.Fatalf("marker after clipboard missing: %+v", snap.texts)
	}

	// PointerID > 9 in raw payload is rejected.
	touchesBefore := len(snap.touches)
	c.sendRawInput(rawTouchPayload(70, transport.InputTouchDown, 10, 100, 100, 100))
	c.sendInput(transport.Input{InputID: 71, Type: transport.InputText, PointerID: 0xFF, Text: "after-bad-pointer"})
	if ack := c.readAck(); ack.InputID != 71 {
		t.Fatalf("after bad pointer ack = %d, want 71", ack.InputID)
	}
	snap = fs.Snapshot()
	if len(snap.touches) != touchesBefore {
		t.Fatalf("bad pointer applied: %+v", snap.touches)
	}

	// Error applying is not ACKed; the next input is.
	fs.FailNextText()
	c.sendInput(transport.Input{InputID: 80, Type: transport.InputText, PointerID: 0xFF, Text: "will-fail"})
	c.sendInput(transport.Input{InputID: 81, Type: transport.InputText, PointerID: 0xFF, Text: "ok-after-fail"})
	if ack := c.readAck(); ack.InputID != 81 {
		t.Fatalf("after failed apply ack = %d, want 81", ack.InputID)
	}
	snap = fs.Snapshot()
	if countText(snap, "will-fail") != 0 || countText(snap, "ok-after-fail") != 1 {
		t.Fatalf("failed apply texts = %+v", snap.texts)
	}

	if fs.NoteCount(fx.id) == 0 {
		t.Fatal("NoteActivity not called for encrypted input")
	}
}

func TestFeedbackWrongSourceAndRetransmit(t *testing.T) {
	fs := newFakeSessions()
	fx := fixtureFor(t, fs, testSessionID1, store.SessionStateActive)
	srv, addr := startTestServer(t, fs)
	c := newTestClient(t, addr, fx, testNonce(1))

	data := patternBytes(1500)
	srv.HandleVideo(fx.id, capture.VideoFrame{PTSMicros: 10, Keyframe: true, Data: data})
	shards := readVideoShards(t, c, 2)
	if shards[1].pkt.Seq != 2 {
		t.Fatalf("second shard seq = %d, want 2", shards[1].pkt.Seq)
	}

	// NACK from another source address must be ignored even with correct keys and session.
	other := connectUDP(t, addr)
	payload, err := transport.EncodeFeedback(transport.Feedback{
		Type:    transport.FeedbackNACK,
		FrameID: 1,
		Nacks:   []transport.NackEntry{{GroupID: 0, ShardIndex: 0}},
	})
	if err != nil {
		t.Fatalf("EncodeFeedback: %v", err)
	}
	wire, err := transport.EncodePacket(transport.Packet{
		Channel:   transport.ChannelFeedback,
		SessionID: fx.raw,
		Seq:       1,
		Payload:   payload,
	}, c.keys.C2SFeedback)
	if err != nil {
		t.Fatalf("EncodePacket: %v", err)
	}
	if _, err := other.Write(wire); err != nil {
		t.Fatalf("write other feedback: %v", err)
	}

	c.sendFeedback(transport.Feedback{
		Type:    transport.FeedbackNACK,
		FrameID: 1,
		Nacks:   []transport.NackEntry{{GroupID: 0, ShardIndex: 0}},
	})
	retrans := readPacket(t, c.conn, c.keys.S2CVideo, 3*time.Second)
	if retrans.Channel != transport.ChannelVideo {
		t.Fatalf("retransmit channel = %d", retrans.Channel)
	}
	if retrans.Seq != 3 {
		t.Fatalf("retransmit seq = %d, want 3", retrans.Seq)
	}
	if !bytes.Equal(retrans.Payload, shards[0].pkt.Payload) {
		t.Fatal("retransmitted payload mismatch")
	}
	// If feedback from the wrong address had been accepted there would be a
	// second retransmitted packet queued.
	expectNoPacket(t, c.conn, 150*time.Millisecond)
}

func TestTamperedAndReplayedInputIgnored(t *testing.T) {
	fs := newFakeSessions()
	fx := fixtureFor(t, fs, testSessionID1, store.SessionStateActive)
	_, addr := startTestServer(t, fs)
	c := newTestClient(t, addr, fx, testNonce(1))

	in1 := transport.Input{InputID: 1, Type: transport.InputTouchDown, PointerID: 0, XNorm: 1000, YNorm: 2000, Pressure: 3000}
	_, dgram1 := c.encodeInput(in1)
	c.write(dgram1)
	if ack := c.readAck(); ack.InputID != 1 {
		t.Fatalf("initial input ack = %d, want 1", ack.InputID)
	}

	// Exact replay (same seq) is discarded; if processed, deduplication
	// would emit an extra ACK for input_id 1 before the marker.
	c.write(dgram1)
	c.sendInput(transport.Input{InputID: 2, Type: transport.InputText, PointerID: 0xFF, Text: "marker"})
	if ack := c.readAck(); ack.InputID != 2 {
		t.Fatalf("after replay ack = %d, want 2", ack.InputID)
	}
	snap := fs.Snapshot()
	if len(snap.touches) != 1 || len(snap.texts) != 1 || snap.texts[0].text != "marker" {
		t.Fatalf("after replay calls touches=%+v texts=%+v", snap.touches, snap.texts)
	}

	// Manipulated encrypted packet is discarded without applying.
	_, dgram3 := c.encodeInput(transport.Input{InputID: 3, Type: transport.InputTouchDown, PointerID: 0, XNorm: 1, YNorm: 2, Pressure: 3})
	dgram3[transport.HeaderSize+3] ^= 0xff
	c.write(dgram3)
	c.sendInput(transport.Input{InputID: 4, Type: transport.InputText, PointerID: 0xFF, Text: "after-tamper"})
	if ack := c.readAck(); ack.InputID != 4 {
		t.Fatalf("after tamper ack = %d, want 4", ack.InputID)
	}
	snap = fs.Snapshot()
	if len(snap.touches) != 1 || len(snap.texts) != 2 {
		t.Fatalf("tampered packet applied: touches=%+v texts=%+v", snap.touches, snap.texts)
	}
}
