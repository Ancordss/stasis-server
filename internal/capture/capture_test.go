package capture

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// Test fakes

type fakeProcess struct {
	killOnce sync.Once
	done     chan struct{}
	kills    atomic.Int32
	waitErr  error
}

func newFakeProcess() *fakeProcess {
	return &fakeProcess{done: make(chan struct{})}
}

func (p *fakeProcess) Wait() error {
	<-p.done
	return p.waitErr
}

func (p *fakeProcess) Kill() error {
	p.kills.Add(1)
	p.killOnce.Do(func() { close(p.done) })
	return nil
}

type adbSnapshot struct {
	reverseCalls      int
	reverseHost       string
	reverseSocket     string
	reversePort       int
	pushCalls         int
	pushHost          string
	pushLocal         string
	pushRemote        string
	removeCalls       int
	removeHadDeadline bool
	removeRemaining   time.Duration
	shellCalls        int
	shellHost         string
	shellArgs         []string
}

type fakeADB struct {
	mu sync.Mutex

	reverseCalls  int
	reverseHost   string
	reverseSocket string
	reversePort   int
	reverseErr    error

	pushCalls  int
	pushHost   string
	pushLocal  string
	pushRemote string
	pushErr    error

	removeCalls       int
	removeHadDeadline bool
	removeRemaining   time.Duration

	shellCalls int
	shellHost  string
	shellArgs  []string
	shellErr   error
	shellFn    func(ctx context.Context, port int) (Process, error)
}

func (f *fakeADB) Reverse(ctx context.Context, host, socketName string, port int) error {
	f.mu.Lock()
	f.reverseCalls++
	f.reverseHost = host
	f.reverseSocket = socketName
	f.reversePort = port
	err := f.reverseErr
	f.mu.Unlock()
	return err
}

func (f *fakeADB) Push(ctx context.Context, host, localPath, remotePath string) error {
	f.mu.Lock()
	f.pushCalls++
	f.pushHost = host
	f.pushLocal = localPath
	f.pushRemote = remotePath
	err := f.pushErr
	f.mu.Unlock()
	return err
}

func (f *fakeADB) RemoveReverse(ctx context.Context, host, socketName string) error {
	f.mu.Lock()
	f.removeCalls++
	if deadline, ok := ctx.Deadline(); ok {
		f.removeHadDeadline = true
		f.removeRemaining = time.Until(deadline)
	}
	f.mu.Unlock()
	return nil
}

func (f *fakeADB) StartShell(ctx context.Context, host string, args ...string) (Process, error) {
	f.mu.Lock()
	f.shellCalls++
	f.shellHost = host
	f.shellArgs = append([]string(nil), args...)
	err := f.shellErr
	fn := f.shellFn
	port := f.reversePort
	f.mu.Unlock()

	if err != nil {
		return nil, err
	}
	if fn != nil {
		return fn(ctx, port)
	}
	return newFakeProcess(), nil
}

func (f *fakeADB) snapshot() adbSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return adbSnapshot{
		reverseCalls:      f.reverseCalls,
		reverseHost:       f.reverseHost,
		reverseSocket:     f.reverseSocket,
		reversePort:       f.reversePort,
		pushCalls:         f.pushCalls,
		pushHost:          f.pushHost,
		pushLocal:         f.pushLocal,
		pushRemote:        f.pushRemote,
		removeCalls:       f.removeCalls,
		removeHadDeadline: f.removeHadDeadline,
		removeRemaining:   f.removeRemaining,
		shellCalls:        f.shellCalls,
		shellHost:         f.shellHost,
		shellArgs:         append([]string(nil), f.shellArgs...),
	}
}

// ---------------------------------------------------------------------------
// Harness for a real loopback scrcpy-like server

type harnessOpts struct {
	videoID              uint32
	audioID              uint32
	videoBytes           []byte
	audioBytes           []byte
	closeVideoAfterWrite bool
	closeAudioAfterWrite bool
	serveControl         bool
}

type harness struct {
	fake        *fakeADB
	jar         string
	startApp    chan []byte
	controlReq  chan int
	controlResp chan []byte
	stop        chan struct{}
	stopOnce    sync.Once
	proc        *fakeProcess
	sess        *Session
}

func newHarness(t *testing.T, spec Spec, opts harnessOpts) (*harness, *Session, error) {
	t.Helper()

	jar := filepath.Join(t.TempDir(), "scrcpy-server.jar")
	if err := os.WriteFile(jar, []byte("fake-server"), 0o600); err != nil {
		t.Fatalf("write jar: %v", err)
	}
	if opts.videoID == 0 {
		opts.videoID = expectedVideoCodecID(spec.VideoCodec)
	}
	if opts.audioID == 0 {
		opts.audioID = audioCodecAAC
	}

	h := &harness{
		fake:        &fakeADB{},
		jar:         jar,
		startApp:    make(chan []byte, 1),
		controlReq:  make(chan int, 4),
		controlResp: make(chan []byte, 4),
		stop:        make(chan struct{}),
	}

	h.fake.shellFn = func(ctx context.Context, port int) (Process, error) {
		v, err := dialLocal(port)
		if err != nil {
			return nil, err
		}
		a, err := dialLocal(port)
		if err != nil {
			_ = v.Close()
			return nil, err
		}
		c, err := dialLocal(port)
		if err != nil {
			_ = v.Close()
			_ = a.Close()
			return nil, err
		}
		p := newFakeProcess()
		h.proc = p
		go h.serve(v, a, c, opts)
		return p, nil
	}

	t.Cleanup(func() {
		if h.sess != nil {
			_ = h.sess.Close()
		}
		h.stopClose()
	})

	sess, err := Start(context.Background(), spec, "emulator-5554", h.fake, jar)
	if err != nil {
		return h, nil, err
	}
	h.sess = sess
	return h, sess, nil
}

func (h *harness) stopClose() {
	h.stopOnce.Do(func() { close(h.stop) })
}

func (h *harness) serve(v, a, c net.Conn, opts harnessOpts) {
	defer func() {
		_ = v.Close()
		_ = a.Close()
		_ = c.Close()
	}()

	if err := writeU32(v, opts.videoID); err != nil {
		return
	}
	if err := writeU32(a, opts.audioID); err != nil {
		return
	}

	var hdr [2]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return
	}
	body := make([]byte, int(hdr[1]))
	if _, err := io.ReadFull(c, body); err != nil {
		return
	}
	msg := make([]byte, 2+len(body))
	msg[0] = hdr[0]
	msg[1] = hdr[1]
	copy(msg[2:], body)
	select {
	case h.startApp <- msg:
	case <-h.stop:
		return
	}

	if len(opts.videoBytes) > 0 {
		if _, err := v.Write(opts.videoBytes); err != nil {
			return
		}
	}
	if opts.closeVideoAfterWrite {
		_ = v.Close()
	}
	if len(opts.audioBytes) > 0 {
		if _, err := a.Write(opts.audioBytes); err != nil {
			return
		}
	}
	if opts.closeAudioAfterWrite {
		_ = a.Close()
	}

	if !opts.serveControl {
		<-h.stop
		return
	}
	for {
		select {
		case <-h.stop:
			return
		case n := <-h.controlReq:
			if n <= 0 {
				continue
			}
			buf := make([]byte, n)
			if _, err := io.ReadFull(c, buf); err != nil {
				return
			}
			select {
			case h.controlResp <- buf:
			case <-h.stop:
				return
			}
		}
	}
}

func (h *harness) readControl(t *testing.T, n int) []byte {
	t.Helper()
	select {
	case h.controlReq <- n:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out requesting control read")
	}
	select {
	case b := <-h.controlResp:
		if len(b) != n {
			t.Fatalf("read %d control bytes, want %d", len(b), n)
		}
		return b
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for control bytes")
	}
	return nil
}

func waitStartApp(t *testing.T, h *harness) []byte {
	t.Helper()
	select {
	case b := <-h.startApp:
		return b
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for START_APP")
	}
	return nil
}

// ---------------------------------------------------------------------------
// Wire helpers

func validSpec() Spec {
	return Spec{
		Package:          "com.example.app",
		Width:            1000,
		Height:           500,
		DPI:              320,
		FPS:              30,
		VideoCodec:       "h264",
		VideoBitrateKbps: 4000,
		AudioCodec:       "aac",
	}
}

func writeJar(t *testing.T) string {
	t.Helper()
	jar := filepath.Join(t.TempDir(), "scrcpy-server.jar")
	if err := os.WriteFile(jar, []byte("fake-server"), 0o600); err != nil {
		t.Fatalf("write jar: %v", err)
	}
	return jar
}

func writeU32(w io.Writer, v uint32) error {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	_, err := w.Write(b[:])
	return err
}

func dialLocal(port int) (net.Conn, error) {
	return net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", fmt.Sprintf("%d", port)), 2*time.Second)
}

func makeRawHeader(raw uint64, size uint32) []byte {
	buf := make([]byte, frameHeaderSize)
	binary.BigEndian.PutUint64(buf[0:8], raw)
	binary.BigEndian.PutUint32(buf[8:12], size)
	return buf
}

func makeRawFrame(raw uint64, data []byte) []byte {
	out := makeRawHeader(raw, uint32(len(data)))
	return append(out, data...)
}

func makeFrame(pts uint64, config, keyframe bool, data []byte) []byte {
	raw := pts & ptsMask
	if config {
		raw |= 1 << 62
	}
	if keyframe {
		raw |= 1 << 61
	}
	return makeRawFrame(raw, data)
}

func makeSessionPacket(w, h uint32) []byte {
	buf := make([]byte, frameHeaderSize)
	buf[0] = 0x80
	binary.BigEndian.PutUint32(buf[4:8], w)
	binary.BigEndian.PutUint32(buf[8:12], h)
	return buf
}

func concat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func recvVideo(t *testing.T, ch <-chan VideoFrame) VideoFrame {
	t.Helper()
	select {
	case f, ok := <-ch:
		if !ok {
			t.Fatal("video channel closed unexpectedly")
		}
		return f
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for video frame")
	}
	return VideoFrame{}
}

func recvAudio(t *testing.T, ch <-chan AudioFrame) AudioFrame {
	t.Helper()
	select {
	case f, ok := <-ch:
		if !ok {
			t.Fatal("audio channel closed unexpectedly")
		}
		return f
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for audio frame")
	}
	return AudioFrame{}
}

func waitDone(t *testing.T, s *Session) {
	t.Helper()
	select {
	case <-s.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for session Done")
	}
}

// ---------------------------------------------------------------------------
// Tests

func TestStartValidation(t *testing.T) {
	jar := writeJar(t)
	valid := validSpec()

	cases := []struct {
		name   string
		mutate func(Spec) Spec
	}{
		{"empty package", func(s Spec) Spec { s.Package = ""; return s }},
		{"package too long", func(s Spec) Spec { s.Package = strings.Repeat("a", 256); return s }},
		{"zero width", func(s Spec) Spec { s.Width = 0; return s }},
		{"zero height", func(s Spec) Spec { s.Height = 0; return s }},
		{"zero dpi", func(s Spec) Spec { s.DPI = 0; return s }},
		{"zero fps", func(s Spec) Spec { s.FPS = 0; return s }},
		{"bad video codec", func(s Spec) Spec { s.VideoCodec = "vp9"; return s }},
		{"zero bitrate", func(s Spec) Spec { s.VideoBitrateKbps = 0; return s }},
		{"bad audio codec", func(s Spec) Spec { s.AudioCodec = "opus"; return s }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeADB{}
			sess, err := Start(context.Background(), tc.mutate(valid), "host", f, jar)
			if err == nil {
				if sess != nil {
					_ = sess.Close()
				}
				t.Fatal("expected validation error")
			}
			if sess != nil {
				t.Fatal("expected nil session on error")
			}
			if snap := f.snapshot(); snap.reverseCalls != 0 || snap.pushCalls != 0 || snap.shellCalls != 0 {
				t.Fatalf("ADB called despite validation error: %+v", snap)
			}
		})
	}

	t.Run("missing jar", func(t *testing.T) {
		f := &fakeADB{}
		missing := filepath.Join(t.TempDir(), "missing.jar")
		sess, err := Start(context.Background(), valid, "host", f, missing)
		if err == nil || sess != nil {
			t.Fatalf("expected missing jar error, got session=%v err=%v", sess, err)
		}
		if snap := f.snapshot(); snap.reverseCalls != 0 {
			t.Fatal("Reverse called for unreadable jar")
		}
	})

	t.Run("jar is directory", func(t *testing.T) {
		f := &fakeADB{}
		sess, err := Start(context.Background(), valid, "host", f, t.TempDir())
		if err == nil || sess != nil {
			t.Fatalf("expected directory jar error, got session=%v err=%v", sess, err)
		}
	})

	t.Run("nil adb", func(t *testing.T) {
		sess, err := Start(context.Background(), valid, "host", nil, jar)
		if err == nil || sess != nil {
			t.Fatalf("expected nil adb error, got session=%v err=%v", sess, err)
		}
	})
}

func TestFullStartFramesAndCleanup(t *testing.T) {
	spec := Spec{
		Package:          "com.example.app",
		Width:            1080,
		Height:           1920,
		DPI:              420,
		FPS:              60,
		VideoCodec:       "h264",
		VideoBitrateKbps: 8000,
		AudioCodec:       "aac",
	}

	videoBytes := concat(
		makeSessionPacket(720, 1600),
		makeFrame(100, true, false, []byte{0x01, 0x02, 0x03}),
		makeFrame(200, false, true, []byte{0x10, 0x11, 0x12, 0x13}),
		makeFrame((1<<60)|300, false, false, []byte{0x20}),
	)
	audioBytes := concat(
		makeFrame(50, true, false, []byte{0xaa}),
		makeFrame(150, false, false, []byte{0xbb, 0xcc}),
	)

	h, sess, err := newHarness(t, spec, harnessOpts{
		videoBytes:   videoBytes,
		audioBytes:   audioBytes,
		serveControl: false,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if h.proc == nil {
		t.Fatal("fake process was not created")
	}

	wantStart := append([]byte{controlTypeStartApp, byte(len(spec.Package))}, []byte(spec.Package)...)
	if got := waitStartApp(t, h); !bytes.Equal(got, wantStart) {
		t.Fatalf("START_APP = % x, want % x", got, wantStart)
	}

	wantVideo := []VideoFrame{
		{PTSMicros: 100, Config: true, Keyframe: false, Data: []byte{0x01, 0x02, 0x03}},
		{PTSMicros: 200, Config: false, Keyframe: true, Data: []byte{0x10, 0x11, 0x12, 0x13}},
		{PTSMicros: (1 << 60) | 300, Config: false, Keyframe: false, Data: []byte{0x20}},
	}
	for i, want := range wantVideo {
		got := recvVideo(t, sess.Video())
		if got.PTSMicros != want.PTSMicros || got.Config != want.Config || got.Keyframe != want.Keyframe || !bytes.Equal(got.Data, want.Data) {
			t.Fatalf("video frame %d = %+v, want %+v", i, got, want)
		}
	}

	wantAudio := []AudioFrame{
		{PTSMicros: 50, Config: true, Data: []byte{0xaa}},
		{PTSMicros: 150, Config: false, Data: []byte{0xbb, 0xcc}},
	}
	for i, want := range wantAudio {
		got := recvAudio(t, sess.Audio())
		if got.PTSMicros != want.PTSMicros || got.Config != want.Config || !bytes.Equal(got.Data, want.Data) {
			t.Fatalf("audio frame %d = %+v, want %+v", i, got, want)
		}
	}

	if err := sess.Err(); err != nil {
		t.Fatalf("Err before close = %v", err)
	}
	select {
	case <-sess.Done():
		t.Fatal("Done closed before Close")
	default:
	}

	snap := h.fake.snapshot()
	if snap.reverseCalls != 1 || snap.pushCalls != 1 || snap.shellCalls != 1 {
		t.Fatalf("ADB calls: reverse=%d push=%d shell=%d", snap.reverseCalls, snap.pushCalls, snap.shellCalls)
	}
	if snap.reverseHost != "emulator-5554" || snap.pushHost != "emulator-5554" || snap.shellHost != "emulator-5554" {
		t.Fatalf("hosts: reverse=%q push=%q shell=%q", snap.reverseHost, snap.pushHost, snap.shellHost)
	}
	if !strings.HasPrefix(snap.reverseSocket, "scrcpy_") || len(snap.reverseSocket) != len("scrcpy_")+8 {
		t.Fatalf("socketName = %q, want scrcpy_<8 hex>", snap.reverseSocket)
	}
	if snap.reversePort <= 0 {
		t.Fatalf("reverse port = %d", snap.reversePort)
	}
	if snap.pushLocal != h.jar || snap.pushRemote != "/data/local/tmp/scrcpy-server.jar" {
		t.Fatalf("push local=%q remote=%q, want local=%q", snap.pushLocal, snap.pushRemote, h.jar)
	}
	if snap.shellHost != "emulator-5554" {
		t.Fatalf("shell host = %q", snap.shellHost)
	}
	sid := strings.TrimPrefix(snap.reverseSocket, "scrcpy_")
	wantArgs := []string{
		"CLASSPATH=/data/local/tmp/scrcpy-server.jar",
		"app_process",
		"/",
		"com.genymobile.scrcpy.Server",
		ServerVersion,
		"scid=" + sid,
		"log_level=info",
		"video=true",
		"audio=true",
		"control=true",
		"video_codec=h264",
		"audio_codec=aac",
		"audio_bit_rate=192000",
		"max_fps=60",
		"video_bit_rate=8000000",
		"new_display=1080x1920/420",
		"vd_system_decorations=false",
		"display_ime_policy=hide",
		"send_device_meta=false",
		"tunnel_forward=false",
		"cleanup=true",
	}
	if !reflect.DeepEqual(snap.shellArgs, wantArgs) {
		t.Fatalf("shell args = %#v\nwant %#v", snap.shellArgs, wantArgs)
	}

	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitDone(t, sess)
	if err := sess.Err(); err != nil {
		t.Fatalf("Err after normal close = %v", err)
	}
	if h.proc.kills.Load() < 1 {
		t.Fatal("process was not killed")
	}
	snap = h.fake.snapshot()
	if snap.removeCalls != 1 {
		t.Fatalf("RemoveReverse calls = %d, want 1", snap.removeCalls)
	}
	if !snap.removeHadDeadline || snap.removeRemaining > reverseBGTime {
		t.Fatalf("RemoveReverse deadline = had=%v remaining=%v", snap.removeHadDeadline, snap.removeRemaining)
	}
	if _, ok := <-sess.Video(); ok {
		t.Fatal("video channel still open after Done")
	}
	if _, ok := <-sess.Audio(); ok {
		t.Fatal("audio channel still open after Done")
	}

	killsAfterClose := h.proc.kills.Load()
	if err := sess.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if snap2 := h.fake.snapshot(); snap2.removeCalls != 1 {
		t.Fatalf("RemoveReverse calls after second Close = %d, want 1", snap2.removeCalls)
	}
	if h.proc.kills.Load() != killsAfterClose {
		t.Fatal("second Close killed process again")
	}
}

func TestStartHEVCWireCodec(t *testing.T) {
	spec := validSpec()
	spec.VideoCodec = "hevc"

	h, sess, err := newHarness(t, spec, harnessOpts{})
	if err != nil {
		t.Fatalf("Start hevc: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	snap := h.fake.snapshot()
	if !containsArg(snap.shellArgs, "video_codec=hevc") {
		t.Fatalf("shell args missing video_codec=hevc: %#v", snap.shellArgs)
	}
}

func containsArg(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

func TestStartCodecMismatch(t *testing.T) {
	cases := []struct {
		name string
		opts harnessOpts
		want string
	}{
		{
			name: "video",
			opts: harnessOpts{videoID: videoCodecHEVC},
			want: "video codec mismatch",
		},
		{
			name: "audio",
			opts: harnessOpts{audioID: 0x00585858},
			want: "audio codec mismatch",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, sess, err := newHarness(t, validSpec(), tc.opts)
			if err == nil {
				if sess != nil {
					_ = sess.Close()
				}
				t.Fatal("expected codec mismatch error")
			}
			if sess != nil {
				t.Fatal("expected nil session")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err, tc.want)
			}
			if h.proc == nil || h.proc.kills.Load() < 1 {
				t.Fatal("process was not killed on codec mismatch")
			}
			snap := h.fake.snapshot()
			if snap.removeCalls != 1 {
				t.Fatalf("RemoveReverse calls = %d, want 1", snap.removeCalls)
			}
			if !snap.removeHadDeadline || snap.removeRemaining > reverseBGTime {
				t.Fatalf("RemoveReverse deadline = had=%v remaining=%v", snap.removeHadDeadline, snap.removeRemaining)
			}
		})
	}
}

func TestStartSetupErrors(t *testing.T) {
	jar := writeJar(t)

	t.Run("reverse error", func(t *testing.T) {
		f := &fakeADB{reverseErr: errors.New("reverse boom")}
		sess, err := Start(context.Background(), validSpec(), "host", f, jar)
		if err == nil || sess != nil {
			t.Fatalf("expected error, got session=%v err=%v", sess, err)
		}
		if !strings.Contains(err.Error(), "reverse boom") {
			t.Fatalf("error = %v", err)
		}
		snap := f.snapshot()
		if snap.reverseCalls != 1 || snap.pushCalls != 0 || snap.shellCalls != 0 {
			t.Fatalf("unexpected calls: %+v", snap)
		}
		if snap.removeCalls != 1 {
			t.Fatalf("RemoveReverse calls = %d, want 1", snap.removeCalls)
		}
		if !snap.removeHadDeadline || snap.removeRemaining > reverseBGTime {
			t.Fatalf("RemoveReverse deadline = had=%v remaining=%v", snap.removeHadDeadline, snap.removeRemaining)
		}
	})

	t.Run("push error", func(t *testing.T) {
		f := &fakeADB{pushErr: errors.New("push boom")}
		sess, err := Start(context.Background(), validSpec(), "host", f, jar)
		if err == nil || sess != nil {
			t.Fatalf("expected error, got session=%v err=%v", sess, err)
		}
		if !strings.Contains(err.Error(), "push boom") {
			t.Fatalf("error = %v", err)
		}
		snap := f.snapshot()
		if snap.reverseCalls != 1 || snap.pushCalls != 1 || snap.shellCalls != 0 {
			t.Fatalf("unexpected calls: %+v", snap)
		}
		if snap.removeCalls != 1 {
			t.Fatalf("RemoveReverse calls = %d, want 1", snap.removeCalls)
		}
	})

	t.Run("start shell error", func(t *testing.T) {
		f := &fakeADB{shellErr: errors.New("shell boom")}
		sess, err := Start(context.Background(), validSpec(), "host", f, jar)
		if err == nil || sess != nil {
			t.Fatalf("expected error, got session=%v err=%v", sess, err)
		}
		if !strings.Contains(err.Error(), "shell boom") {
			t.Fatalf("error = %v", err)
		}
		snap := f.snapshot()
		if snap.reverseCalls != 1 || snap.pushCalls != 1 || snap.shellCalls != 1 {
			t.Fatalf("unexpected calls: %+v", snap)
		}
		if snap.removeCalls != 1 {
			t.Fatalf("RemoveReverse calls = %d, want 1", snap.removeCalls)
		}
	})
}

func TestStartAcceptContextTimeout(t *testing.T) {
	jar := writeJar(t)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	f := &fakeADB{}
	var proc *fakeProcess
	f.shellFn = func(ctx context.Context, port int) (Process, error) {
		// Dial only the video connection so the next Accept blocks until the
		// context deadline.
		conn, err := dialLocal(port)
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = conn.Close() })
		proc = newFakeProcess()
		return proc, nil
	}

	sess, err := Start(ctx, validSpec(), "host", f, jar)
	if err == nil || sess != nil {
		t.Fatalf("expected accept timeout, got session=%v err=%v", sess, err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
	if proc == nil || proc.kills.Load() < 1 {
		t.Fatal("process was not killed on accept timeout")
	}
	snap := f.snapshot()
	if snap.reverseCalls != 1 || snap.pushCalls != 1 || snap.shellCalls != 1 {
		t.Fatalf("unexpected calls: %+v", snap)
	}
	if snap.removeCalls != 1 {
		t.Fatalf("RemoveReverse calls = %d, want 1", snap.removeCalls)
	}
}

func TestSessionCloseIdempotentConcurrent(t *testing.T) {
	h, sess, err := newHarness(t, validSpec(), harnessOpts{serveControl: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	_ = waitStartApp(t, h)

	var wg sync.WaitGroup
	closeErrs := make(chan error, 3)
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			closeErrs <- sess.Close()
		}()
	}
	wg.Wait()
	close(closeErrs)
	for err := range closeErrs {
		if err != nil {
			t.Fatalf("Close returned error: %v", err)
		}
	}

	waitDone(t, sess)
	if err := sess.Err(); err != nil {
		t.Fatalf("Err after normal close = %v", err)
	}
	if _, ok := <-sess.Video(); ok {
		t.Fatal("video channel still open")
	}
	if _, ok := <-sess.Audio(); ok {
		t.Fatal("audio channel still open")
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("repeated Close: %v", err)
	}
	if h.proc == nil || h.proc.kills.Load() < 1 {
		t.Fatal("process was not killed")
	}
	snap := h.fake.snapshot()
	if snap.removeCalls != 1 {
		t.Fatalf("RemoveReverse calls = %d, want 1", snap.removeCalls)
	}
	if !snap.removeHadDeadline || snap.removeRemaining > reverseBGTime {
		t.Fatalf("RemoveReverse deadline = had=%v remaining=%v", snap.removeHadDeadline, snap.removeRemaining)
	}
}

func TestInputGoldenBytes(t *testing.T) {
	h, sess, err := newHarness(t, validSpec(), harnessOpts{serveControl: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	wantStartApp := concat([]byte{controlTypeStartApp, 15}, []byte("com.example.app"))
	if got := waitStartApp(t, h); !bytes.Equal(got, wantStartApp) {
		t.Fatalf("START_APP = % x, want % x", got, wantStartApp)
	}

	ctx := context.Background()

	// Touch down: pointer 0x0102030405060708, center of 1000x500,
	// pressure 0.5.
	wantTouchDown := []byte{
		0x02, 0x00,
		0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
		0x00, 0x00, 0x01, 0xf4,
		0x00, 0x00, 0x00, 0xfa,
		0x03, 0xe8,
		0x01, 0xf4,
		0x80, 0x00,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
	}
	if err := sess.SendTouch(ctx, TouchDown, 0x0102030405060708, 0.5, 0.5, 0.5); err != nil {
		t.Fatalf("SendTouch down: %v", err)
	}
	if got := h.readControl(t, 32); !bytes.Equal(got, wantTouchDown) {
		t.Fatalf("touch down = % x\nwant      % x", got, wantTouchDown)
	}

	// Touch move with clamped coordinates and pressure.
	wantTouchMove := []byte{
		0x02, 0x02,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01,
		0x00, 0x00, 0x03, 0xe7,
		0x00, 0x00, 0x00, 0x00,
		0x03, 0xe8,
		0x01, 0xf4,
		0xff, 0xff,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
	}
	if err := sess.SendTouch(ctx, TouchMove, 1, 1.5, -0.2, 2.0); err != nil {
		t.Fatalf("SendTouch move: %v", err)
	}
	if got := h.readControl(t, 32); !bytes.Equal(got, wantTouchMove) {
		t.Fatalf("touch move = % x\nwant       % x", got, wantTouchMove)
	}

	// Touch up at bottom-left corner, pressure 0.
	wantTouchUp := []byte{
		0x02, 0x01,
		0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x01, 0xf3,
		0x03, 0xe8,
		0x01, 0xf4,
		0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
	}
	if err := sess.SendTouch(ctx, TouchUp, 0x1122334455667788, 0, 1, 0); err != nil {
		t.Fatalf("SendTouch up: %v", err)
	}
	if got := h.readControl(t, 32); !bytes.Equal(got, wantTouchUp) {
		t.Fatalf("touch up = % x\nwant     % x", got, wantTouchUp)
	}

	// Touch cancel.
	wantTouchCancel := []byte{
		0x02, 0x03,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x02,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
		0x03, 0xe8,
		0x01, 0xf4,
		0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
	}
	if err := sess.SendTouch(ctx, TouchCancel, 2, 0, 0, 0); err != nil {
		t.Fatalf("SendTouch cancel: %v", err)
	}
	if got := h.readControl(t, 32); !bytes.Equal(got, wantTouchCancel) {
		t.Fatalf("touch cancel = % x\nwant         % x", got, wantTouchCancel)
	}

	// Text ASCII.
	wantTextASCII := []byte{
		0x01, 0x00, 0x00, 0x00, 0x05,
		'h', 'e', 'l', 'l', 'o',
	}
	if err := sess.SendText(ctx, "hello"); err != nil {
		t.Fatalf("SendText ascii: %v", err)
	}
	if got := h.readControl(t, len(wantTextASCII)); !bytes.Equal(got, wantTextASCII) {
		t.Fatalf("text ascii = % x\nwant          % x", got, wantTextASCII)
	}

	// Empty text writes nothing; the next read must be exactly the key
	// message below.
	if err := sess.SendText(ctx, ""); err != nil {
		t.Fatalf("SendText empty: %v", err)
	}

	// Key down: keycode 29, repeat 0.
	wantKeyDown := []byte{
		0x00, 0x00,
		0x00, 0x00, 0x00, 0x1d,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
	}
	if err := sess.SendKey(ctx, 29, true, 0); err != nil {
		t.Fatalf("SendKey down: %v", err)
	}
	if got := h.readControl(t, len(wantKeyDown)); !bytes.Equal(got, wantKeyDown) {
		t.Fatalf("key down = % x\nwant       % x", got, wantKeyDown)
	}

	// Key up: keycode 4, repeat 3.
	wantKeyUp := []byte{
		0x00, 0x01,
		0x00, 0x00, 0x00, 0x04,
		0x00, 0x00, 0x00, 0x03,
		0x00, 0x00, 0x00, 0x00,
	}
	if err := sess.SendKey(ctx, 4, false, 3); err != nil {
		t.Fatalf("SendKey up: %v", err)
	}
	if got := h.readControl(t, len(wantKeyUp)); !bytes.Equal(got, wantKeyUp) {
		t.Fatalf("key up = % x\nwant     % x", got, wantKeyUp)
	}

	// Multi-byte UTF-8 truncation at 300 bytes: 149 two-byte runes (298
	// bytes) plus a 3-byte euro sign (301 bytes total). The euro sign must
	// be dropped entirely.
	utf8Text := strings.Repeat("¢", 149) + "€"
	truncated := strings.Repeat("¢", 149)
	wantTextTrunc := append([]byte{0x01, 0x00, 0x00, 0x01, 0x2a}, []byte(truncated)...)
	if !utf8.ValidString(truncated) || len(truncated) != 298 {
		t.Fatalf("bad test fixture: len=%d valid=%v", len(truncated), utf8.ValidString(truncated))
	}
	if err := sess.SendText(ctx, utf8Text); err != nil {
		t.Fatalf("SendText utf8: %v", err)
	}
	if got := h.readControl(t, len(wantTextTrunc)); !bytes.Equal(got, wantTextTrunc) {
		t.Fatalf("text trunc = % x\nwant          % x", got, wantTextTrunc)
	}

	// Scroll: center, dx=0.25, dy=-0.5.
	wantScroll := []byte{
		0x03,
		0x00, 0x00, 0x01, 0xf4,
		0x00, 0x00, 0x00, 0xfa,
		0x03, 0xe8,
		0x01, 0xf4,
		0x20, 0x00,
		0xc0, 0x00,
		0x00, 0x00, 0x00, 0x00,
	}
	if err := sess.SendScroll(ctx, 0.5, 0.5, 0.25, -0.5); err != nil {
		t.Fatalf("SendScroll: %v", err)
	}
	if got := h.readControl(t, 21); !bytes.Equal(got, wantScroll) {
		t.Fatalf("scroll = % x\nwant     % x", got, wantScroll)
	}

	// Scroll with clamped position and fixed-point deltas.
	wantScrollClamped := []byte{
		0x03,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x01, 0xf3,
		0x03, 0xe8,
		0x01, 0xf4,
		0x7f, 0xff,
		0x80, 0x01,
		0x00, 0x00, 0x00, 0x00,
	}
	if err := sess.SendScroll(ctx, -1, 2, 5, -5); err != nil {
		t.Fatalf("SendScroll clamped: %v", err)
	}
	if got := h.readControl(t, 21); !bytes.Equal(got, wantScrollClamped) {
		t.Fatalf("scroll clamped = % x\nwant             % x", got, wantScrollClamped)
	}

	// Invalid arguments are rejected before writing anything.
	if err := sess.SendKey(ctx, -1, true, 0); err == nil {
		t.Fatal("SendKey with negative keycode returned nil")
	}
	if err := sess.SendTouch(ctx, TouchAction(99), 0, 0.5, 0.5, 0.5); err == nil {
		t.Fatal("SendTouch with invalid action returned nil")
	}

	// Canceled context is rejected.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sess.SendKey(canceledCtx, 29, true, 0); err == nil {
		t.Fatal("SendKey with canceled context returned nil")
	}

	// Writes on a closed session fail.
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitDone(t, sess)
	if err := sess.SendTouch(ctx, TouchDown, 1, 0.5, 0.5, 0.5); err == nil {
		t.Fatal("SendTouch on closed session returned nil")
	}
	if err := sess.SendKey(ctx, 29, true, 0); err == nil {
		t.Fatal("SendKey on closed session returned nil")
	}
	if err := sess.SendText(ctx, "x"); err == nil {
		t.Fatal("SendText on closed session returned nil")
	}
	if err := sess.SendScroll(ctx, 0.5, 0.5, 0, 0); err == nil {
		t.Fatal("SendScroll on closed session returned nil")
	}
	if err := sess.SendText(ctx, ""); err != nil {
		t.Fatalf("SendText empty on closed session: %v", err)
	}
}

func TestVideoParserSessionPacketFlagsAndAudio(t *testing.T) {
	videoBytes := concat(
		makeSessionPacket(800, 600),
		// raw bit 62 set: config=true, PTS masked to 123.
		makeRawFrame((1<<62)|123, []byte{0x01, 0x02, 0x03}),
		// raw bit 61 set: keyframe=true, PTS masked to 456.
		makeRawFrame((1<<61)|456, []byte{0xaa, 0xbb, 0xcc, 0xdd}),
		// bit 60 is a real PTS bit and must be preserved.
		makeRawFrame((1<<60)|789, []byte{0xee}),
	)
	audioBytes := concat(
		makeFrame(10, true, false, []byte{0x10, 0x11}),
		makeFrame(99, false, false, []byte{0x20}),
	)

	h, sess, err := newHarness(t, validSpec(), harnessOpts{
		videoBytes:   videoBytes,
		audioBytes:   audioBytes,
		serveControl: true,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	_ = waitStartApp(t, h)

	wantVideo := []VideoFrame{
		{PTSMicros: 123, Config: true, Keyframe: false, Data: []byte{0x01, 0x02, 0x03}},
		{PTSMicros: 456, Config: false, Keyframe: true, Data: []byte{0xaa, 0xbb, 0xcc, 0xdd}},
		{PTSMicros: (1 << 60) | 789, Config: false, Keyframe: false, Data: []byte{0xee}},
	}
	for i, want := range wantVideo {
		got := recvVideo(t, sess.Video())
		if got.PTSMicros != want.PTSMicros || got.Config != want.Config || got.Keyframe != want.Keyframe || !bytes.Equal(got.Data, want.Data) {
			t.Fatalf("video frame %d = %+v, want %+v", i, got, want)
		}
	}

	wantAudio := []AudioFrame{
		{PTSMicros: 10, Config: true, Data: []byte{0x10, 0x11}},
		{PTSMicros: 99, Config: false, Data: []byte{0x20}},
	}
	for i, want := range wantAudio {
		got := recvAudio(t, sess.Audio())
		if got.PTSMicros != want.PTSMicros || got.Config != want.Config || !bytes.Equal(got.Data, want.Data) {
			t.Fatalf("audio frame %d = %+v, want %+v", i, got, want)
		}
	}

	// The session packet changed dimensions to 800x600; SendTouch must map
	// against the new size: x=round(0.5*799)=400, y=round(0.5*599)=300.
	wantTouch := []byte{
		0x02, 0x00,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x07,
		0x00, 0x00, 0x01, 0x90,
		0x00, 0x00, 0x01, 0x2c,
		0x03, 0x20,
		0x02, 0x58,
		0x80, 0x00,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
	}
	if err := sess.SendTouch(context.Background(), TouchDown, 7, 0.5, 0.5, 0.5); err != nil {
		t.Fatalf("SendTouch: %v", err)
	}
	if got := h.readControl(t, 32); !bytes.Equal(got, wantTouch) {
		t.Fatalf("touch after dimension update = % x\nwant                          % x", got, wantTouch)
	}
	if err := sess.Err(); err != nil {
		t.Fatalf("Err = %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitDone(t, sess)
}

func TestStreamParserErrors(t *testing.T) {
	cases := []struct {
		name                 string
		videoBytes           []byte
		audioBytes           []byte
		closeVideoAfterWrite bool
		closeAudioAfterWrite bool
	}{
		{
			name:                 "video truncated payload",
			videoBytes:           append(makeRawHeader(1, 10), 0x01, 0x02, 0x03),
			closeVideoAfterWrite: true,
		},
		{
			name:       "video zero size",
			videoBytes: makeRawHeader(2, 0),
		},
		{
			name:       "video size over 16MiB",
			videoBytes: makeRawHeader(3, maxFrameSize+1),
		},
		{
			name:                 "audio truncated payload",
			audioBytes:           append(makeRawHeader(1, 5), 0x01, 0x02),
			closeAudioAfterWrite: true,
		},
		{
			name:       "audio zero size",
			audioBytes: makeRawHeader(2, 0),
		},
		{
			name:       "audio size over 16MiB",
			audioBytes: makeRawHeader(3, maxFrameSize+1),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, sess, err := newHarness(t, validSpec(), harnessOpts{
				videoBytes:           tc.videoBytes,
				audioBytes:           tc.audioBytes,
				closeVideoAfterWrite: tc.closeVideoAfterWrite,
				closeAudioAfterWrite: tc.closeAudioAfterWrite,
			})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}

			waitDone(t, sess)
			if sess.Err() == nil {
				t.Fatal("Err is nil after stream parser error")
			}
			select {
			case _, ok := <-sess.Video():
				if ok {
					t.Fatal("video channel produced a frame on error path")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("video channel not closed")
			}
			select {
			case _, ok := <-sess.Audio():
				if ok {
					t.Fatal("audio channel produced a frame on error path")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("audio channel not closed")
			}

			if h.proc == nil || h.proc.kills.Load() < 1 {
				t.Fatal("process was not killed after stream error")
			}
			snap := h.fake.snapshot()
			if snap.removeCalls != 1 {
				t.Fatalf("RemoveReverse calls = %d, want 1", snap.removeCalls)
			}

			if err := sess.Close(); err != nil {
				t.Fatalf("Close after error: %v", err)
			}
			if snap2 := h.fake.snapshot(); snap2.removeCalls != 1 {
				t.Fatalf("RemoveReverse calls after Close = %d, want 1", snap2.removeCalls)
			}
		})
	}
}

func TestParserTruncatedHeaderError(t *testing.T) {
	h, sess, err := newHarness(t, validSpec(), harnessOpts{
		videoBytes:           []byte{0x01, 0x02},
		closeVideoAfterWrite: true,
		audioBytes:           nil,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitDone(t, sess)
	if sess.Err() == nil {
		t.Fatal("Err is nil after truncated header")
	}
	if h.proc == nil || h.proc.kills.Load() < 1 {
		t.Fatal("process was not killed")
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
