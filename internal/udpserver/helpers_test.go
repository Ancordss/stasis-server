package udpserver

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"stasis.local/server/internal/capture"
	"stasis.local/server/internal/session"
	"stasis.local/server/internal/store"
	"stasis.local/server/internal/transport"
)

const (
	testSessionID1 = "11111111-2222-4333-8444-555555555555"
	testSessionID2 = "66666666-7777-4888-8999-aaaaaaaaaaaa"
)

type touchCall struct {
	sessionID string
	action    capture.TouchAction
	pointerID uint64
	xNorm     float64
	yNorm     float64
	pressure  float64
}

type keyCall struct {
	sessionID string
	keycode   int32
	down      bool
	repeat    uint16
}

type textCall struct {
	sessionID string
	text      string
}

type scrollCall struct {
	sessionID string
	xNorm     float64
	yNorm     float64
	dxNorm    float64
	dyNorm    float64
}

type fakeSubscription struct {
	ch           chan session.Event
	unsubscribed chan struct{}
	unsubCalls   int
}

type fakeSessions struct {
	mu       sync.Mutex
	sessions map[string]store.Session

	noteErr      error
	failNextText bool

	noteAttempts int
	noteCalls    []string
	touches      []touchCall
	keys         []keyCall
	texts        []textCall
	scrolls      []scrollCall

	subs       map[string][]*fakeSubscription
	subCalls   map[string]int
	unsubCalls map[string]int
}

func newFakeSessions() *fakeSessions {
	return &fakeSessions{
		sessions:   make(map[string]store.Session),
		subs:       make(map[string][]*fakeSubscription),
		subCalls:   make(map[string]int),
		unsubCalls: make(map[string]int),
	}
}

func (f *fakeSessions) AddSession(s store.Session) {
	f.mu.Lock()
	f.sessions[s.ID] = s
	f.mu.Unlock()
}

func (f *fakeSessions) SetNoteErr(err error) {
	f.mu.Lock()
	f.noteErr = err
	f.mu.Unlock()
}

func (f *fakeSessions) FailNextText() {
	f.mu.Lock()
	f.failNextText = true
	f.mu.Unlock()
}

func (f *fakeSessions) GetSession(ctx context.Context, id string) (store.Session, error) {
	if err := ctx.Err(); err != nil {
		return store.Session{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[id]
	if !ok {
		return store.Session{}, fmt.Errorf("%w: session %s", store.ErrNotFound, id)
	}
	return s, nil
}

func (f *fakeSessions) NoteActivity(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.noteAttempts++
	if f.noteErr != nil {
		return f.noteErr
	}
	f.noteCalls = append(f.noteCalls, id)
	return nil
}

func (f *fakeSessions) SendTouch(_ context.Context, sessionID string, action capture.TouchAction, pointerID uint64, xNorm, yNorm, pressure float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.touches = append(f.touches, touchCall{
		sessionID: sessionID,
		action:    action,
		pointerID: pointerID,
		xNorm:     xNorm,
		yNorm:     yNorm,
		pressure:  pressure,
	})
	return nil
}

func (f *fakeSessions) SendKey(_ context.Context, sessionID string, keycode int32, down bool, repeat uint16) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys = append(f.keys, keyCall{sessionID: sessionID, keycode: keycode, down: down, repeat: repeat})
	return nil
}

func (f *fakeSessions) SendText(_ context.Context, sessionID, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNextText {
		f.failNextText = false
		return errors.New("injected send text failure")
	}
	f.texts = append(f.texts, textCall{sessionID: sessionID, text: text})
	return nil
}

func (f *fakeSessions) SendScroll(_ context.Context, sessionID string, xNorm, yNorm, dxNorm, dyNorm float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scrolls = append(f.scrolls, scrollCall{sessionID: sessionID, xNorm: xNorm, yNorm: yNorm, dxNorm: dxNorm, dyNorm: dyNorm})
	return nil
}

func (f *fakeSessions) Subscribe(sessionID string) (<-chan session.Event, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sub := &fakeSubscription{
		ch:           make(chan session.Event, 32),
		unsubscribed: make(chan struct{}),
	}
	f.subs[sessionID] = append(f.subs[sessionID], sub)
	f.subCalls[sessionID]++
	return sub.ch, func() {
		f.mu.Lock()
		sub.unsubCalls++
		f.unsubCalls[sessionID]++
		first := sub.unsubCalls == 1
		f.mu.Unlock()
		if first {
			close(sub.unsubscribed)
		}
	}
}

func (f *fakeSessions) Emit(sessionID string, ev session.Event) {
	f.mu.Lock()
	subs := append([]*fakeSubscription(nil), f.subs[sessionID]...)
	f.mu.Unlock()
	for _, sub := range subs {
		sub.ch <- ev
	}
}

func (f *fakeSessions) Subscription(sessionID string, idx int) *fakeSubscription {
	f.mu.Lock()
	defer f.mu.Unlock()
	subs := f.subs[sessionID]
	if idx < 0 || idx >= len(subs) {
		return nil
	}
	return subs[idx]
}

func (f *fakeSessions) SubCount(sessionID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.subCalls[sessionID]
}

func (f *fakeSessions) SubUnsubCalls(sessionID string, idx int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	subs := f.subs[sessionID]
	if idx < 0 || idx >= len(subs) {
		return -1
	}
	return subs[idx].unsubCalls
}

func (f *fakeSessions) UnsubCount(sessionID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.unsubCalls[sessionID]
}

func (f *fakeSessions) NoteCount(sessionID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, id := range f.noteCalls {
		if id == sessionID {
			n++
		}
	}
	return n
}

func (f *fakeSessions) NoteAttempts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.noteAttempts
}

type fakeSnapshot struct {
	touches []touchCall
	keys    []keyCall
	texts   []textCall
	scrolls []scrollCall
}

func (f *fakeSessions) Snapshot() fakeSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fakeSnapshot{
		touches: append([]touchCall(nil), f.touches...),
		keys:    append([]keyCall(nil), f.keys...),
		texts:   append([]textCall(nil), f.texts...),
		scrolls: append([]scrollCall(nil), f.scrolls...),
	}
}

type fixture struct {
	id     string
	raw    [16]byte
	secret []byte
}

func fixtureFor(t *testing.T, fs *fakeSessions, id, state string) fixture {
	t.Helper()
	raw, err := transport.SessionIDFromString(id)
	if err != nil {
		t.Fatalf("SessionIDFromString(%q): %v", id, err)
	}
	secret := make([]byte, sessionSecretSize)
	for i := range secret {
		secret[i] = byte(i*13 + len(id))
	}
	if state != "" {
		fs.AddSession(store.Session{
			ID:     id,
			State:  state,
			Secret: base64.RawURLEncoding.EncodeToString(secret),
		})
	}
	return fixture{id: id, raw: raw, secret: secret}
}

func testNonce(seed byte) [16]byte {
	var nonce [16]byte
	for i := range nonce {
		nonce[i] = seed + byte(i)
	}
	return nonce
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("reserve udp port: %v", err)
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	if err := pc.Close(); err != nil {
		t.Fatalf("close reserved port: %v", err)
	}
	return port
}

func startTestServer(t *testing.T, fs *fakeSessions) (*Server, *net.UDPAddr) {
	t.Helper()
	for attempt := 0; attempt < 10; attempt++ {
		port := freeUDPPort(t)
		srv, err := New(Config{
			Bind:             fmt.Sprintf("127.0.0.1:%d", port),
			MaxDatagramBytes: 1200,
		}, fs)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := srv.Start(context.Background()); err != nil {
			_ = srv.Close()
			continue
		}
		t.Cleanup(func() { _ = srv.Close() })
		addr, ok := srv.LocalAddr().(*net.UDPAddr)
		if !ok || addr == nil {
			t.Fatalf("LocalAddr after Start = %#v", srv.LocalAddr())
		}
		return srv, &net.UDPAddr{IP: append(net.IP(nil), addr.IP...), Port: addr.Port, Zone: addr.Zone}
	}
	t.Fatal("could not bind loopback udp test server")
	return nil, nil
}

func connectUDP(t *testing.T, server *net.UDPAddr) *net.UDPConn {
	t.Helper()
	conn, err := net.DialUDP("udp", nil, server)
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func readPacket(t *testing.T, conn *net.UDPConn, key []byte, timeout time.Duration) transport.Packet {
	t.Helper()
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	buf := make([]byte, 2048)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("read udp packet: %v", err)
	}
	pkt, err := transport.DecodePacket(buf[:n], key)
	if err != nil {
		t.Fatalf("DecodePacket: %v", err)
	}
	return pkt
}

func expectNoPacket(t *testing.T, conn *net.UDPConn, timeout time.Duration) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	buf := make([]byte, 2048)
	n, err := conn.Read(buf)
	if err == nil {
		t.Fatalf("unexpected udp datagram (%d bytes)", n)
	}
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("expected read timeout, got %v", err)
	}
}

func sendHello(t *testing.T, conn *net.UDPConn, fx fixture, secret []byte, nonce [16]byte) {
	t.Helper()
	payload, err := transport.NewHelloPayload(fx.raw, secret, nonce)
	if err != nil {
		t.Fatalf("NewHelloPayload: %v", err)
	}
	dgram, err := transport.EncodeHandshake(fx.raw, payload)
	if err != nil {
		t.Fatalf("EncodeHandshake: %v", err)
	}
	if _, err := conn.Write(dgram); err != nil {
		t.Fatalf("write hello: %v", err)
	}
}

func handshake(t *testing.T, conn *net.UDPConn, fx fixture, secret []byte, nonce [16]byte) transport.Keys {
	t.Helper()
	sendHello(t, conn, fx, secret, nonce)
	pkt := readPacket(t, conn, nil, 3*time.Second)
	if pkt.Channel != transport.ChannelHandshake {
		t.Fatalf("handshake reply channel = %d, want %d", pkt.Channel, transport.ChannelHandshake)
	}
	if pkt.SessionID != fx.raw {
		t.Fatalf("handshake reply session mismatch")
	}
	serverNonce, err := transport.VerifyAcceptPayload(fx.raw, secret, nonce, pkt.Payload)
	if err != nil {
		t.Fatalf("VerifyAcceptPayload: %v", err)
	}
	keys, err := transport.DeriveKeys(secret, nonce, serverNonce)
	if err != nil {
		t.Fatalf("DeriveKeys: %v", err)
	}
	return keys
}

type testClient struct {
	t *testing.T

	conn      *net.UDPConn
	raw       [16]byte
	sessionID string
	keys      transport.Keys

	inputSeq    uint64
	feedbackSeq uint64

	lastServerFeedbackSeq uint64
}

func newTestClient(t *testing.T, server *net.UDPAddr, fx fixture, nonce [16]byte) *testClient {
	t.Helper()
	conn := connectUDP(t, server)
	keys := handshake(t, conn, fx, fx.secret, nonce)
	return &testClient{
		t:         t,
		conn:      conn,
		raw:       fx.raw,
		sessionID: fx.id,
		keys:      keys,
	}
}

func (c *testClient) write(dgram []byte) {
	c.t.Helper()
	if _, err := c.conn.Write(dgram); err != nil {
		c.t.Fatalf("write udp: %v", err)
	}
}

func (c *testClient) encodeInput(in transport.Input) (uint64, []byte) {
	c.t.Helper()
	c.inputSeq++
	payload, err := transport.EncodeInput(in)
	if err != nil {
		c.t.Fatalf("EncodeInput: %v", err)
	}
	dgram, err := transport.EncodePacket(transport.Packet{
		Channel:   transport.ChannelInput,
		SessionID: c.raw,
		Seq:       c.inputSeq,
		Payload:   payload,
	}, c.keys.C2SInput)
	if err != nil {
		c.t.Fatalf("EncodePacket input: %v", err)
	}
	return c.inputSeq, dgram
}

func (c *testClient) sendInput(in transport.Input) {
	c.t.Helper()
	_, dgram := c.encodeInput(in)
	c.write(dgram)
}

func (c *testClient) sendRawInput(payload []byte) {
	c.t.Helper()
	c.inputSeq++
	dgram, err := transport.EncodePacket(transport.Packet{
		Channel:   transport.ChannelInput,
		SessionID: c.raw,
		Seq:       c.inputSeq,
		Payload:   payload,
	}, c.keys.C2SInput)
	if err != nil {
		c.t.Fatalf("EncodePacket raw input: %v", err)
	}
	c.write(dgram)
}

func (c *testClient) sendRawFeedbackPayload(payload []byte) {
	c.t.Helper()
	c.feedbackSeq++
	dgram, err := transport.EncodePacket(transport.Packet{
		Channel:   transport.ChannelFeedback,
		SessionID: c.raw,
		Seq:       c.feedbackSeq,
		Payload:   payload,
	}, c.keys.C2SFeedback)
	if err != nil {
		c.t.Fatalf("EncodePacket feedback: %v", err)
	}
	c.write(dgram)
}

func (c *testClient) sendFeedback(fb transport.Feedback) {
	c.t.Helper()
	payload, err := transport.EncodeFeedback(fb)
	if err != nil {
		c.t.Fatalf("EncodeFeedback: %v", err)
	}
	c.sendRawFeedbackPayload(payload)
}

func (c *testClient) readAck() transport.Feedback {
	c.t.Helper()
	pkt := readPacket(c.t, c.conn, c.keys.S2CFeedback, 3*time.Second)
	if pkt.Channel != transport.ChannelFeedback {
		c.t.Fatalf("ack channel = %d, want %d", pkt.Channel, transport.ChannelFeedback)
	}
	fb, err := transport.DecodeFeedback(pkt.Payload)
	if err != nil {
		c.t.Fatalf("DecodeFeedback: %v", err)
	}
	if fb.Type != transport.FeedbackInputAck {
		c.t.Fatalf("feedback type = %d, want INPUT_ACK", fb.Type)
	}
	if pkt.Seq <= c.lastServerFeedbackSeq {
		c.t.Fatalf("server feedback seq %d not monotonic after %d", pkt.Seq, c.lastServerFeedbackSeq)
	}
	c.lastServerFeedbackSeq = pkt.Seq
	return fb
}

type receivedShard struct {
	pkt   transport.Packet
	shard transport.VideoShard
}

func readVideoShards(t *testing.T, c *testClient, n int) []receivedShard {
	t.Helper()
	out := make([]receivedShard, 0, n)
	for range n {
		pkt := readPacket(t, c.conn, c.keys.S2CVideo, 3*time.Second)
		if pkt.Channel != transport.ChannelVideo {
			t.Fatalf("video channel = %d, want %d", pkt.Channel, transport.ChannelVideo)
		}
		sh, err := transport.DecodeVideoShard(pkt.Payload)
		if err != nil {
			t.Fatalf("DecodeVideoShard: %v", err)
		}
		out = append(out, receivedShard{pkt: pkt, shard: sh})
	}
	return out
}

func reconstructFrame(t *testing.T, shards []receivedShard, frameSize int) []byte {
	t.Helper()
	if len(shards) == 0 {
		t.Fatal("no shards to reconstruct")
	}
	k := shards[0].shard.GroupDataShards
	byIndex := make(map[uint16][]byte)
	for _, rs := range shards {
		if rs.shard.GroupID != 0 {
			t.Fatalf("unexpected group %d in single-group frame", rs.shard.GroupID)
		}
		if !rs.shard.Parity {
			byIndex[rs.shard.ShardIndex] = rs.shard.Data
		}
	}
	out := make([]byte, 0, int(k)*transport.VideoShardSize)
	for i := uint16(0); i < k; i++ {
		d, ok := byIndex[i]
		if !ok {
			t.Fatalf("missing data shard %d", i)
		}
		out = append(out, d...)
	}
	if len(out) < frameSize {
		t.Fatalf("reconstructed length %d < frame size %d", len(out), frameSize)
	}
	return out[:frameSize]
}

func patternBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*31 + 7) % 251)
	}
	return b
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func approxEqual(t *testing.T, what string, got, want float64) {
	t.Helper()
	diff := got - want
	if diff < 0 {
		diff = -diff
	}
	if diff > 1e-9 {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func serverHasPeer(srv *Server, sessionID string) bool {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return srv.peers[sessionID] != nil
}

func serverPeerRatio(srv *Server, sessionID string) (float64, bool) {
	srv.mu.Lock()
	p := srv.peers[sessionID]
	srv.mu.Unlock()
	if p == nil {
		return 0, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fecRatio, true
}
