package session

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"stasis.local/server/internal/capture"
	"stasis.local/server/internal/config"
	"stasis.local/server/internal/store"
)

const (
	testWaitTimeout = 3 * time.Second
	testPackage     = "com.example.stream"
	testHost        = "10.0.0.5"
)

func testProfiles() map[string]config.Profile {
	return map[string]config.Profile{
		"phone_free": {
			Width:            720,
			Height:           1600,
			DPI:              320,
			FPS:              30,
			VideoCodec:       "h264",
			VideoBitrateKbps: 3000,
			AudioCodec:       "aac",
		},
		"phone_pro": {
			Width:            1080,
			Height:           2400,
			DPI:              420,
			FPS:              60,
			VideoCodec:       "hevc",
			VideoBitrateKbps: 15000,
			AudioCodec:       "aac",
		},
	}
}

func cloneProfiles(in map[string]config.Profile) map[string]config.Profile {
	out := make(map[string]config.Profile, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func testConfig() Config {
	return Config{
		MaxConcurrent:     1,
		Grace:             700 * time.Millisecond,
		InactivityTimeout: 5 * time.Second,
		IdlePauseAfter:    0,
		IdleStopAfter:     0,
		Profiles:          testProfiles(),
	}
}

func profileParams(name string) Params {
	p := testProfiles()[name]
	return Params{
		Width:            p.Width,
		Height:           p.Height,
		DPI:              p.DPI,
		FPS:              p.FPS,
		VideoCodec:       p.VideoCodec,
		VideoBitrateKbps: p.VideoBitrateKbps,
		AudioCodec:       p.AudioCodec,
	}
}

// --- fakes ---

type fakeInstances struct {
	mu         sync.Mutex
	host       string
	events     []string
	resume     []string
	ip         []string
	pause      []string
	stop       []string
	resumeErr  error
	ipErr      error
	pauseErr   error
	stopErr    error
	resumeGate chan struct{}
	ipGate     chan struct{}
	pauseCh    chan string
	stopCh     chan string
}

func newFakeInstances() *fakeInstances {
	return &fakeInstances{host: testHost}
}

func waitGate(ctx context.Context, gate chan struct{}) error {
	if gate == nil {
		return nil
	}
	select {
	case <-gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeInstances) GetInstance(ctx context.Context, id string) (store.Instance, error) {
	return store.Instance{ID: id, Name: "default", State: store.InstanceStateRunning}, nil
}

func (f *fakeInstances) ResumeInstance(ctx context.Context, id string) (store.Instance, error) {
	f.mu.Lock()
	f.resume = append(f.resume, id)
	f.events = append(f.events, "resume")
	gate, err := f.resumeGate, f.resumeErr
	f.mu.Unlock()
	if err := waitGate(ctx, gate); err != nil {
		return store.Instance{}, err
	}
	if err != nil {
		return store.Instance{}, err
	}
	return store.Instance{ID: id, State: store.InstanceStateRunning}, nil
}

func (f *fakeInstances) ContainerIP(ctx context.Context, id string) (string, error) {
	f.mu.Lock()
	f.ip = append(f.ip, id)
	f.events = append(f.events, "ip")
	gate, err, host := f.ipGate, f.ipErr, f.host
	f.mu.Unlock()
	if err := waitGate(ctx, gate); err != nil {
		return "", err
	}
	if err != nil {
		return "", err
	}
	return host, nil
}

func (f *fakeInstances) PauseInstance(ctx context.Context, id string) (store.Instance, error) {
	f.mu.Lock()
	f.pause = append(f.pause, id)
	f.events = append(f.events, "pause")
	err, ch := f.pauseErr, f.pauseCh
	f.mu.Unlock()
	if ch != nil {
		select {
		case ch <- id:
		default:
		}
	}
	if err != nil {
		return store.Instance{}, err
	}
	return store.Instance{ID: id, State: store.InstanceStatePaused}, nil
}

func (f *fakeInstances) StopInstance(ctx context.Context, id string) (store.Instance, error) {
	f.mu.Lock()
	f.stop = append(f.stop, id)
	f.events = append(f.events, "stop")
	err, ch := f.stopErr, f.stopCh
	f.mu.Unlock()
	if ch != nil {
		select {
		case ch <- id:
		default:
		}
	}
	if err != nil {
		return store.Instance{}, err
	}
	return store.Instance{ID: id, State: store.InstanceStateStopped}, nil
}

func (f *fakeInstances) calls() (resume, ip, pause, stop []string, events []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.resume), slices.Clone(f.ip), slices.Clone(f.pause), slices.Clone(f.stop), slices.Clone(f.events)
}

type touchCall struct {
	ctx       context.Context
	action    capture.TouchAction
	pointerID uint64
	xNorm     float64
	yNorm     float64
	pressure  float64
}

type keyCall struct {
	ctx     context.Context
	keycode int32
	down    bool
	repeat  uint16
}

type textCall struct {
	ctx  context.Context
	text string
}

type scrollCall struct {
	ctx    context.Context
	xNorm  float64
	yNorm  float64
	dxNorm float64
	dyNorm float64
}

type fakeCapture struct {
	mu         sync.Mutex
	videoCh    chan capture.VideoFrame
	audioCh    chan capture.AudioFrame
	done       chan struct{}
	doneOnce   sync.Once
	err        error
	closeCount int
	touch      []touchCall
	key        []keyCall
	text       []textCall
	scroll     []scrollCall
	sendErr    error
}

func newFakeCapture() *fakeCapture {
	return &fakeCapture{
		videoCh: make(chan capture.VideoFrame),
		audioCh: make(chan capture.AudioFrame),
		done:    make(chan struct{}),
	}
}

func (c *fakeCapture) Video() <-chan capture.VideoFrame { return c.videoCh }
func (c *fakeCapture) Audio() <-chan capture.AudioFrame { return c.audioCh }
func (c *fakeCapture) Done() <-chan struct{}            { return c.done }

func (c *fakeCapture) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *fakeCapture) Close() error {
	c.mu.Lock()
	c.closeCount++
	c.mu.Unlock()
	c.doneOnce.Do(func() { close(c.done) })
	return nil
}

func (c *fakeCapture) finish(err error) {
	c.mu.Lock()
	c.err = err
	c.mu.Unlock()
	c.doneOnce.Do(func() { close(c.done) })
}

func (c *fakeCapture) closeCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeCount
}

func (c *fakeCapture) SendTouch(ctx context.Context, action capture.TouchAction, pointerID uint64, xNorm, yNorm, pressure float64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.touch = append(c.touch, touchCall{ctx: ctx, action: action, pointerID: pointerID, xNorm: xNorm, yNorm: yNorm, pressure: pressure})
	return c.sendErr
}

func (c *fakeCapture) SendKey(ctx context.Context, keycode int32, down bool, repeat uint16) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.key = append(c.key, keyCall{ctx: ctx, keycode: keycode, down: down, repeat: repeat})
	return c.sendErr
}

func (c *fakeCapture) SendText(ctx context.Context, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.text = append(c.text, textCall{ctx: ctx, text: text})
	return c.sendErr
}

func (c *fakeCapture) SendScroll(ctx context.Context, xNorm, yNorm, dxNorm, dyNorm float64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.scroll = append(c.scroll, scrollCall{ctx: ctx, xNorm: xNorm, yNorm: yNorm, dxNorm: dxNorm, dyNorm: dyNorm})
	return c.sendErr
}

type startCall struct {
	spec capture.Spec
	host string
}

type fakeCaptureFactory struct {
	mu       sync.Mutex
	calls    []startCall
	captures []*fakeCapture
	startErr error
	gate     chan struct{}
}

func (f *fakeCaptureFactory) Start(ctx context.Context, spec capture.Spec, host string) (CaptureSession, error) {
	f.mu.Lock()
	f.calls = append(f.calls, startCall{spec: spec, host: host})
	gate, err := f.gate, f.startErr
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	c := newFakeCapture()
	f.mu.Lock()
	f.captures = append(f.captures, c)
	f.mu.Unlock()
	return c, nil
}

func (f *fakeCaptureFactory) setGate(gate chan struct{}) {
	f.mu.Lock()
	f.gate = gate
	f.mu.Unlock()
}

func (f *fakeCaptureFactory) openGate() {
	f.mu.Lock()
	if f.gate != nil {
		select {
		case <-f.gate:
		default:
			close(f.gate)
		}
	}
	f.mu.Unlock()
}

func (f *fakeCaptureFactory) startCalls() []startCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeCaptureFactory) captured() []*fakeCapture {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.captures)
}

func (f *fakeCaptureFactory) lastCapture() *fakeCapture {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.captures) == 0 {
		return nil
	}
	return f.captures[len(f.captures)-1]
}

type fakeSink struct {
	mu           sync.Mutex
	video        []capture.VideoFrame
	audio        []capture.AudioFrame
	videoSession []string
	audioSession []string
}

func (s *fakeSink) HandleVideo(sessionID string, frame capture.VideoFrame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.videoSession = append(s.videoSession, sessionID)
	s.video = append(s.video, frame)
}

func (s *fakeSink) HandleAudio(sessionID string, frame capture.AudioFrame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audioSession = append(s.audioSession, sessionID)
	s.audio = append(s.audio, frame)
}

func (s *fakeSink) snapshot() (video []capture.VideoFrame, audio []capture.AudioFrame, videoSession, audioSession []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.video), slices.Clone(s.audio), slices.Clone(s.videoSession), slices.Clone(s.audioSession)
}

// --- harness ---

type harness struct {
	t          *testing.T
	st         *store.Store
	inst       *fakeInstances
	factory    *fakeCaptureFactory
	sink       *fakeSink
	mgr        *Manager
	instanceID string
	ctx        context.Context
}

func newHarnessBase(t *testing.T, mutate func(*Config), sink MediaSink, packages ...string) *harness {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stasis.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	ctx := context.Background()
	instanceID, err := st.EnsureDefaultInstance(ctx)
	if err != nil {
		st.Close()
		t.Fatalf("EnsureDefaultInstance: %v", err)
	}
	if len(packages) == 0 {
		packages = []string{testPackage}
	}
	for _, pkg := range packages {
		if _, err := st.UpsertApp(ctx, store.App{InstanceID: instanceID, Package: pkg, Label: pkg}); err != nil {
			st.Close()
			t.Fatalf("UpsertApp(%s): %v", pkg, err)
		}
	}
	cfg := testConfig()
	if mutate != nil {
		mutate(&cfg)
	}
	inst := newFakeInstances()
	factory := &fakeCaptureFactory{}
	var fs *fakeSink
	if sink != nil {
		fs, _ = sink.(*fakeSink)
	}
	mgr, err := New(cfg, st, inst, factory, sink)
	if err != nil {
		st.Close()
		t.Fatalf("New: %v", err)
	}
	h := &harness{t: t, st: st, inst: inst, factory: factory, sink: fs, mgr: mgr, instanceID: instanceID, ctx: ctx}
	t.Cleanup(func() {
		mgr.Close()
		_ = st.Close()
	})
	return h
}

func (h *harness) start() {
	h.t.Helper()
	if err := h.mgr.Start(h.ctx); err != nil {
		h.t.Fatalf("Start: %v", err)
	}
}

func newHarness(t *testing.T, mutate func(*Config), sink MediaSink, packages ...string) *harness {
	t.Helper()
	h := newHarnessBase(t, mutate, sink, packages...)
	h.start()
	return h
}

// --- wait helpers ---

func waitFor(t *testing.T, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(testWaitTimeout)
	for {
		if fn() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitState(t *testing.T, st *store.Store, id, want string) store.Session {
	t.Helper()
	var got store.Session
	waitFor(t, fmt.Sprintf("session %s state %s", id, want), func() bool {
		s, err := st.GetSession(context.Background(), id)
		if err != nil {
			return false
		}
		got = s
		return s.State == want
	})
	return got
}

func waitEvent(t *testing.T, ch <-chan Event) Event {
	t.Helper()
	timer := time.NewTimer(testWaitTimeout)
	defer timer.Stop()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatalf("event channel closed while waiting for event")
		}
		return ev
	case <-timer.C:
		t.Fatalf("timed out waiting for event")
		return Event{}
	}
}

func expectNoEvent(t *testing.T, ch <-chan Event, d time.Duration) {
	t.Helper()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case ev, ok := <-ch:
		if ok {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-timer.C:
	}
}

func waitChan(t *testing.T, ch <-chan string, what string) string {
	t.Helper()
	timer := time.NewTimer(testWaitTimeout)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", what)
		return ""
	}
}

func expectNoChan(t *testing.T, ch <-chan string, d time.Duration, what string) {
	t.Helper()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case v := <-ch:
		t.Fatalf("unexpected %s: %s", what, v)
	case <-timer.C:
	}
}

func sendVideo(t *testing.T, ch chan capture.VideoFrame, frame capture.VideoFrame) {
	t.Helper()
	timer := time.NewTimer(testWaitTimeout)
	defer timer.Stop()
	select {
	case ch <- frame:
	case <-timer.C:
		t.Fatalf("timed out sending video frame")
	}
}

func sendAudio(t *testing.T, ch chan capture.AudioFrame, frame capture.AudioFrame) {
	t.Helper()
	timer := time.NewTimer(testWaitTimeout)
	defer timer.Stop()
	select {
	case ch <- frame:
	case <-timer.C:
		t.Fatalf("timed out sending audio frame")
	}
}

// --- New validation ---

func TestNewValidation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "stasis.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	inst := newFakeInstances()
	factory := &fakeCaptureFactory{}

	valid := testConfig()
	mgr, err := New(valid, st, inst, factory, nil)
	if err != nil {
		t.Fatalf("New(valid, media nil): %v", err)
	}
	if mgr == nil {
		t.Fatalf("New returned nil manager")
	}

	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"max concurrent zero", func(c *Config) { c.MaxConcurrent = 0 }},
		{"max concurrent negative", func(c *Config) { c.MaxConcurrent = -1 }},
		{"grace zero", func(c *Config) { c.Grace = 0 }},
		{"grace negative", func(c *Config) { c.Grace = -time.Second }},
		{"inactivity zero", func(c *Config) { c.InactivityTimeout = 0 }},
		{"inactivity negative", func(c *Config) { c.InactivityTimeout = -time.Second }},
		{"idle pause negative", func(c *Config) { c.IdlePauseAfter = -time.Second }},
		{"idle stop negative", func(c *Config) { c.IdleStopAfter = -time.Second }},
		{"idle stop before pause", func(c *Config) { c.IdlePauseAfter = 2 * time.Second; c.IdleStopAfter = time.Second }},
		{"profiles nil", func(c *Config) { c.Profiles = nil }},
		{"profiles empty", func(c *Config) { c.Profiles = map[string]config.Profile{} }},
	}
	addBadProfile := func(name string, mutate func(*config.Profile)) {
		cases = append(cases, struct {
			name   string
			mutate func(*Config)
		}{name, func(c *Config) {
			profiles := cloneProfiles(testProfiles())
			p := profiles["phone_free"]
			mutate(&p)
			profiles["broken"] = p
			c.Profiles = profiles
		}})
	}
	addBadProfile("bad width", func(p *config.Profile) { p.Width = 0 })
	addBadProfile("bad height", func(p *config.Profile) { p.Height = -1 })
	addBadProfile("bad dpi", func(p *config.Profile) { p.DPI = 0 })
	addBadProfile("bad fps", func(p *config.Profile) { p.FPS = 0 })
	addBadProfile("bad video codec", func(p *config.Profile) { p.VideoCodec = "vp9" })
	addBadProfile("bad bitrate", func(p *config.Profile) { p.VideoBitrateKbps = 0 })
	addBadProfile("bad audio codec", func(p *config.Profile) { p.AudioCodec = "opus" })

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			tc.mutate(&cfg)
			if _, err := New(cfg, st, inst, factory, nil); err == nil {
				t.Fatalf("New expected error")
			}
		})
	}

	t.Run("nil store", func(t *testing.T) {
		if _, err := New(testConfig(), nil, inst, factory, nil); err == nil {
			t.Fatalf("New expected error for nil store")
		}
	})
	t.Run("nil instances", func(t *testing.T) {
		if _, err := New(testConfig(), st, nil, factory, nil); err == nil {
			t.Fatalf("New expected error for nil instances")
		}
	})
	t.Run("nil captures", func(t *testing.T) {
		if _, err := New(testConfig(), st, inst, nil, nil); err == nil {
			t.Fatalf("New expected error for nil captures")
		}
	})
	_ = ctx
}

// --- profile selection / capabilities ---

func TestProfileSelectionNegotiation(t *testing.T) {
	free := profileParams("phone_free")
	pro := profileParams("phone_pro")

	cases := []struct {
		name    string
		caps    Capabilities
		want    Params
		wantErr bool
	}{
		{name: "empty caps picks lowest free", caps: Capabilities{}, want: free},
		{name: "pro capabilities select pro", caps: Capabilities{
			MaxWidth: 1080, MaxHeight: 2400, MaxFPS: 60,
			VideoCodecs: []string{"hevc"}, AudioCodecs: []string{"aac"},
			MaxBitrateKbps: 15000, Orientation: "portrait",
		}, want: pro},
		{name: "free capabilities select free", caps: Capabilities{
			MaxWidth: 720, MaxHeight: 1600, MaxFPS: 30,
			VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"},
			MaxBitrateKbps: 3000,
		}, want: free},
		{name: "video codec limits to h264", caps: Capabilities{VideoCodecs: []string{"h264"}}, want: free},
		{name: "audio codec only still picks highest", caps: Capabilities{AudioCodecs: []string{"aac"}}, want: pro},
		{name: "orientation alone accepted picks highest", caps: Capabilities{Orientation: "landscape"}, want: pro},
		{name: "max width narrows to free", caps: Capabilities{MaxWidth: 800}, want: free},
		{name: "max width equals free allows both picks pro", caps: Capabilities{MaxWidth: 1080}, want: pro},
		{name: "max height too small", caps: Capabilities{MaxHeight: 1200}, wantErr: true},
		{name: "fps too low", caps: Capabilities{MaxFPS: 24}, wantErr: true},
		{name: "bitrate too low", caps: Capabilities{MaxBitrateKbps: 1000}, wantErr: true},
		{name: "unknown audio codec", caps: Capabilities{AudioCodecs: []string{"opus"}}, wantErr: true},
		{name: "unknown video codec", caps: Capabilities{VideoCodecs: []string{"vp9"}}, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil, nil)
			sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, tc.caps)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidCapabilities) {
					t.Fatalf("CreateSession err = %v, want ErrInvalidCapabilities", err)
				}
				active, err := h.st.ListActiveSessions(h.ctx, h.instanceID)
				if err != nil {
					t.Fatalf("ListActiveSessions: %v", err)
				}
				if len(active) != 0 {
					t.Fatalf("failed capability negotiation persisted sessions: %+v", active)
				}
				return
			}
			if err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			if sess.State != store.SessionStatePreparing {
				t.Fatalf("CreateSession state = %q, want preparing", sess.State)
			}
			got := Params{
				Width: sess.Width, Height: sess.Height, DPI: sess.DPI, FPS: sess.FPS,
				VideoCodec: sess.VideoCodec, VideoBitrateKbps: sess.VideoBitrateKbps, AudioCodec: sess.AudioCodec,
			}
			if got != tc.want {
				t.Fatalf("negotiated params = %+v, want %+v", got, tc.want)
			}
			active := waitState(t, h.st, sess.ID, store.SessionStateActive)
			got = Params{
				Width: active.Width, Height: active.Height, DPI: active.DPI, FPS: active.FPS,
				VideoCodec: active.VideoCodec, VideoBitrateKbps: active.VideoBitrateKbps, AudioCodec: active.AudioCodec,
			}
			if got != tc.want {
				t.Fatalf("stored params = %+v, want %+v", got, tc.want)
			}
			calls := h.factory.startCalls()
			if len(calls) != 1 {
				t.Fatalf("capture Start calls = %d, want 1", len(calls))
			}
			wantSpec := capture.Spec{
				Package: testPackage, Width: tc.want.Width, Height: tc.want.Height, DPI: tc.want.DPI, FPS: tc.want.FPS,
				VideoCodec: tc.want.VideoCodec, VideoBitrateKbps: tc.want.VideoBitrateKbps, AudioCodec: tc.want.AudioCodec,
			}
			if calls[0].spec != wantSpec {
				t.Fatalf("capture spec = %+v, want %+v", calls[0].spec, wantSpec)
			}
			if calls[0].host != testHost {
				t.Fatalf("capture host = %q, want %q", calls[0].host, testHost)
			}
		})
	}
}

func TestProfileSelectionTieDeterministic(t *testing.T) {
	h := newHarness(t, func(c *Config) {
		base := config.Profile{Width: 720, Height: 1600, FPS: 30, VideoCodec: "h264", VideoBitrateKbps: 3000, AudioCodec: "aac"}
		alpha := base
		alpha.DPI = 320
		beta := base
		beta.DPI = 420
		c.Profiles = map[string]config.Profile{"alpha": alpha, "beta": beta}
	}, nil)
	for _, caps := range []Capabilities{{}, {AudioCodecs: []string{"aac"}}} {
		sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, caps)
		if err != nil {
			t.Fatalf("CreateSession(%+v): %v", caps, err)
		}
		if sess.DPI != 320 {
			t.Fatalf("tie-break DPI = %d, want 320 (alpha profile)", sess.DPI)
		}
		if err := h.mgr.CloseSession(h.ctx, sess.ID, "test"); err != nil {
			t.Fatalf("CloseSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateClosed)
	}
}

// --- CreateSession basics ---

func TestCreateSessionBeforeStartAndValidation(t *testing.T) {
	h := newHarnessBase(t, nil, nil)
	if _, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{}); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("CreateSession before Start err = %v, want ErrNotStarted", err)
	}
	h.start()
	if _, err := h.mgr.CreateSession(h.ctx, "", testPackage, Capabilities{}); err == nil {
		t.Fatalf("CreateSession empty instance expected error")
	}
	if _, err := h.mgr.CreateSession(h.ctx, h.instanceID, "  ", Capabilities{}); err == nil {
		t.Fatalf("CreateSession empty package expected error")
	}
	if _, err := h.mgr.CreateSession(h.ctx, h.instanceID, "com.missing", Capabilities{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("CreateSession missing app err = %v, want store.ErrNotFound", err)
	}
}

func TestCreateSessionSuccessAndActivationEvent(t *testing.T) {
	h := newHarness(t, nil, nil)
	h.factory.setGate(make(chan struct{}))
	sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if sess.State != store.SessionStatePreparing {
		t.Fatalf("returned state = %q, want preparing", sess.State)
	}
	if sess.Reason != "" {
		t.Fatalf("returned reason = %q, want empty", sess.Reason)
	}
	raw, err := base64.RawURLEncoding.DecodeString(sess.Secret)
	if err != nil || len(raw) != 32 {
		t.Fatalf("secret decode err=%v len=%d, want 32 bytes base64url", err, len(raw))
	}
	if got := profileParams("phone_free"); sess.Width != got.Width || sess.Height != got.Height || sess.DPI != got.DPI ||
		sess.FPS != got.FPS || sess.VideoCodec != got.VideoCodec || sess.VideoBitrateKbps != got.VideoBitrateKbps ||
		sess.AudioCodec != got.AudioCodec {
		t.Fatalf("stored params mismatch: %+v", sess)
	}

	waitFor(t, "capture Start call", func() bool { return len(h.factory.startCalls()) == 1 })
	events, unsub := h.mgr.Subscribe(sess.ID)
	defer unsub()

	h.factory.openGate()
	ev := waitEvent(t, events)
	if ev.Type != "state" || ev.State != store.SessionStateActive || ev.Reason != "" {
		t.Fatalf("active event = %+v", ev)
	}
	if ev.Params == nil || *ev.Params != profileParams("phone_free") {
		t.Fatalf("active event params = %+v, want %+v", ev.Params, profileParams("phone_free"))
	}
	active := waitState(t, h.st, sess.ID, store.SessionStateActive)
	if active.State != store.SessionStateActive || active.Reason != "" {
		t.Fatalf("stored active session = %+v", active)
	}
	if active.Secret != sess.Secret {
		t.Fatalf("secret changed after activation")
	}

	resume, ip, pause, stop, _ := h.inst.calls()
	if len(resume) != 1 || resume[0] != h.instanceID {
		t.Fatalf("resume calls = %v, want [%s]", resume, h.instanceID)
	}
	if len(ip) != 1 || ip[0] != h.instanceID {
		t.Fatalf("ContainerIP calls = %v, want [%s]", ip, h.instanceID)
	}
	if len(pause) != 0 || len(stop) != 0 {
		t.Fatalf("unexpected idle calls pause=%v stop=%v", pause, stop)
	}

	calls := h.factory.startCalls()
	got := profileParams("phone_free")
	wantSpec := capture.Spec{
		Package: testPackage, Width: got.Width, Height: got.Height, DPI: got.DPI, FPS: got.FPS,
		VideoCodec: got.VideoCodec, VideoBitrateKbps: got.VideoBitrateKbps, AudioCodec: got.AudioCodec,
	}
	if calls[0].spec != wantSpec {
		t.Fatalf("capture spec = %+v, want %+v", calls[0].spec, wantSpec)
	}
	if calls[0].host != testHost {
		t.Fatalf("capture host = %q, want %q", calls[0].host, testHost)
	}
	if cap := h.factory.lastCapture(); cap == nil {
		t.Fatalf("capture not created")
	}
}

func TestCreateSessionConflictAndMaxConcurrent(t *testing.T) {
	t.Run("conflict same package", func(t *testing.T) {
		h := newHarness(t, nil, nil)
		first, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
		if err != nil {
			t.Fatalf("first CreateSession: %v", err)
		}
		_, err = h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
		var exists *SessionExistsError
		if !errors.As(err, &exists) {
			t.Fatalf("second CreateSession err = %v, want *SessionExistsError", err)
		}
		if exists.ID != first.ID {
			t.Fatalf("SessionExistsError.ID = %q, want %q", exists.ID, first.ID)
		}
		if !errors.Is(err, ErrAlreadyExists) {
			t.Fatalf("errors.Is(err, ErrAlreadyExists) = false, err=%v", err)
		}
	})

	t.Run("max concurrent", func(t *testing.T) {
		const p1, p2, p3 = "com.example.a", "com.example.b", "com.example.c"
		h := newHarness(t, func(c *Config) { c.MaxConcurrent = 2 }, nil, p1, p2, p3)
		if _, err := h.mgr.CreateSession(h.ctx, h.instanceID, p1, Capabilities{}); err != nil {
			t.Fatalf("CreateSession p1: %v", err)
		}
		if _, err := h.mgr.CreateSession(h.ctx, h.instanceID, p2, Capabilities{}); err != nil {
			t.Fatalf("CreateSession p2: %v", err)
		}
		if _, err := h.mgr.CreateSession(h.ctx, h.instanceID, p3, Capabilities{}); !errors.Is(err, ErrMaxConcurrent) {
			t.Fatalf("CreateSession p3 err = %v, want ErrMaxConcurrent", err)
		}
	})
}

func TestActivationFailurePaths(t *testing.T) {
	cases := []struct {
		name       string
		configure  func(h *harness)
		wantReason string
		gate       func(h *harness)
	}{
		{
			name: "resume failure",
			configure: func(h *harness) {
				h.inst.mu.Lock()
				h.inst.resumeGate = make(chan struct{})
				h.inst.resumeErr = errors.New("resume boom")
				h.inst.mu.Unlock()
			},
			gate: func(h *harness) {
				h.inst.mu.Lock()
				close(h.inst.resumeGate)
				h.inst.mu.Unlock()
			},
			wantReason: "instance_error",
		},
		{
			name: "container ip failure",
			configure: func(h *harness) {
				h.inst.mu.Lock()
				h.inst.ipGate = make(chan struct{})
				h.inst.ipErr = errors.New("ip boom")
				h.inst.mu.Unlock()
			},
			gate: func(h *harness) {
				h.inst.mu.Lock()
				close(h.inst.ipGate)
				h.inst.mu.Unlock()
			},
			wantReason: "instance_error",
		},
		{
			name: "capture failure",
			configure: func(h *harness) {
				h.factory.setGate(make(chan struct{}))
				h.factory.mu.Lock()
				h.factory.startErr = errors.New("capture boom")
				h.factory.mu.Unlock()
			},
			gate: func(h *harness) {
				h.factory.openGate()
			},
			wantReason: "capture_failed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil, nil)
			tc.configure(h)
			sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
			if err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			events, unsub := h.mgr.Subscribe(sess.ID)
			defer unsub()

			tc.gate(h)
			ev := waitEvent(t, events)
			if ev.Type != "state" || ev.State != store.SessionStateClosed || ev.Reason != tc.wantReason {
				t.Fatalf("closed event = %+v, want closed reason %q", ev, tc.wantReason)
			}
			got := waitState(t, h.st, sess.ID, store.SessionStateClosed)
			if got.Reason != tc.wantReason {
				t.Fatalf("stored closed reason = %q, want %q", got.Reason, tc.wantReason)
			}
			if h.factory.lastCapture() != nil {
				t.Fatalf("capture unexpectedly created on failure path")
			}
			if err := h.mgr.SendText(h.ctx, sess.ID, "x"); !errors.Is(err, ErrInvalidState) {
				t.Fatalf("input after closed err = %v, want ErrInvalidState", err)
			}
			expectNoEvent(t, events, 80*time.Millisecond)
		})
	}
}

func TestCaptureDoneClosesSession(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantReason string
	}{
		{name: "capture error", err: errors.New("decoder died"), wantReason: "capture_failed"},
		{name: "capture ended cleanly", err: nil, wantReason: "capture_ended"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil, nil)
			sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
			if err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			waitState(t, h.st, sess.ID, store.SessionStateActive)
			cap := h.factory.lastCapture()
			if cap == nil {
				t.Fatalf("capture missing")
			}
			events, unsub := h.mgr.Subscribe(sess.ID)
			defer unsub()

			cap.finish(tc.err)
			ev := waitEvent(t, events)
			if ev.Type != "state" || ev.State != store.SessionStateClosed || ev.Reason != tc.wantReason {
				t.Fatalf("closed event = %+v, want closed reason %q", ev, tc.wantReason)
			}
			got := waitState(t, h.st, sess.ID, store.SessionStateClosed)
			if got.Reason != tc.wantReason {
				t.Fatalf("stored reason = %q, want %q", got.Reason, tc.wantReason)
			}
			waitFor(t, "capture Close called once", func() bool { return cap.closeCalls() == 1 })
			if err := h.mgr.SendTouch(h.ctx, sess.ID, capture.TouchDown, 1, 0.5, 0.5, 0.5); !errors.Is(err, ErrInvalidState) {
				t.Fatalf("input after capture done err = %v, want ErrInvalidState", err)
			}
		})
	}
}

func TestCloseDuringPreparingClosesNewCapture(t *testing.T) {
	h := newHarness(t, nil, nil)
	h.factory.setGate(make(chan struct{}))
	sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	waitFor(t, "capture Start called", func() bool { return len(h.factory.startCalls()) == 1 })
	events, unsub := h.mgr.Subscribe(sess.ID)
	defer unsub()

	if err := h.mgr.CloseSession(h.ctx, sess.ID, "client_close"); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	ev := waitEvent(t, events)
	if ev.Type != "state" || ev.State != store.SessionStateClosed || ev.Reason != "client_close" {
		t.Fatalf("closed event = %+v, want client_close", ev)
	}
	closed := waitState(t, h.st, sess.ID, store.SessionStateClosed)
	if closed.Reason != "client_close" {
		t.Fatalf("stored reason = %q, want client_close", closed.Reason)
	}

	h.factory.openGate()
	waitFor(t, "capture created and closed", func() bool {
		cap := h.factory.lastCapture()
		return cap != nil && cap.closeCalls() == 1
	})
	waitFor(t, "capture count", func() bool { return len(h.factory.captured()) == 1 })
	ended := waitState(t, h.st, sess.ID, store.SessionStateClosed)
	if ended.Reason != "client_close" {
		t.Fatalf("store reason changed to %q after activation completed", ended.Reason)
	}
	expectNoEvent(t, events, 120*time.Millisecond)
}

// --- inactivity, grace, suspend, NoteActivity ---

func TestInactivitySuspendReactivateAndGraceExpiry(t *testing.T) {
	h := newHarness(t, func(c *Config) {
		c.InactivityTimeout = 50 * time.Millisecond
		c.Grace = 500 * time.Millisecond
	}, nil)
	sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	waitState(t, h.st, sess.ID, store.SessionStateActive)
	cap := h.factory.lastCapture()
	events, unsub := h.mgr.Subscribe(sess.ID)
	defer unsub()

	ev := waitEvent(t, events)
	if ev.Type != "state" || ev.State != store.SessionStateSuspended || ev.Reason != "udp_inactivity" {
		t.Fatalf("first suspended event = %+v", ev)
	}
	susp := waitState(t, h.st, sess.ID, store.SessionStateSuspended)
	if susp.Reason != "udp_inactivity" {
		t.Fatalf("stored suspend reason = %q", susp.Reason)
	}
	if cap.closeCalls() != 0 {
		t.Fatalf("capture closed during suspension")
	}

	if err := h.mgr.NoteActivity(h.ctx, sess.ID); err != nil {
		t.Fatalf("NoteActivity: %v", err)
	}
	ev = waitEvent(t, events)
	if ev.Type != "state" || ev.State != store.SessionStateActive {
		t.Fatalf("reactivation event = %+v", ev)
	}
	wantParams := profileParams("phone_free")
	if ev.Params == nil || *ev.Params != wantParams {
		t.Fatalf("reactivation params = %+v, want %+v", ev.Params, wantParams)
	}
	active := waitState(t, h.st, sess.ID, store.SessionStateActive)
	if active.Reason != "" {
		t.Fatalf("reactivated reason = %q, want empty", active.Reason)
	}
	if cap.closeCalls() != 0 {
		t.Fatalf("capture closed after reactivation")
	}

	// Another inactivity cycle suspends again, and now grace expires.
	ev = waitEvent(t, events)
	if ev.State != store.SessionStateSuspended || ev.Reason != "udp_inactivity" {
		t.Fatalf("second suspended event = %+v", ev)
	}
	ev = waitEvent(t, events)
	if ev.Type != "state" || ev.State != store.SessionStateClosed || ev.Reason != "grace_expired" {
		t.Fatalf("grace expiry event = %+v", ev)
	}
	closed := waitState(t, h.st, sess.ID, store.SessionStateClosed)
	if closed.Reason != "grace_expired" {
		t.Fatalf("stored grace reason = %q", closed.Reason)
	}
	waitFor(t, "capture Close after grace", func() bool { return cap.closeCalls() == 1 })
}

func TestNoteActivityPreparingAndClosed(t *testing.T) {
	t.Run("preparing ignored", func(t *testing.T) {
		h := newHarness(t, nil, nil)
		h.factory.setGate(make(chan struct{}))
		sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		waitFor(t, "capture Start called", func() bool { return len(h.factory.startCalls()) == 1 })
		if err := h.mgr.NoteActivity(h.ctx, sess.ID); err != nil {
			t.Fatalf("NoteActivity preparing err = %v, want nil", err)
		}
		h.factory.openGate()
		waitState(t, h.st, sess.ID, store.SessionStateActive)
	})
	t.Run("closed and missing", func(t *testing.T) {
		h := newHarness(t, nil, nil)
		sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateActive)
		if err := h.mgr.CloseSession(h.ctx, sess.ID, "done"); err != nil {
			t.Fatalf("CloseSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateClosed)
		if err := h.mgr.NoteActivity(h.ctx, sess.ID); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("NoteActivity closed err = %v, want ErrInvalidState", err)
		}
		if err := h.mgr.NoteActivity(h.ctx, "missing-id"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("NoteActivity missing err = %v, want store.ErrNotFound", err)
		}
	})
}

func TestExplicitSuspendSession(t *testing.T) {
	t.Run("active suspend idempotent and closed invalid", func(t *testing.T) {
		h := newHarness(t, nil, nil)
		sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateActive)
		cap := h.factory.lastCapture()
		events, unsub := h.mgr.Subscribe(sess.ID)
		defer unsub()

		if err := h.mgr.SuspendSession(h.ctx, sess.ID, "client_suspend"); err != nil {
			t.Fatalf("SuspendSession: %v", err)
		}
		ev := waitEvent(t, events)
		if ev.Type != "state" || ev.State != store.SessionStateSuspended || ev.Reason != "client_suspend" {
			t.Fatalf("suspend event = %+v", ev)
		}
		susp := waitState(t, h.st, sess.ID, store.SessionStateSuspended)
		if susp.Reason != "client_suspend" {
			t.Fatalf("stored reason = %q", susp.Reason)
		}
		if cap.closeCalls() != 0 {
			t.Fatalf("capture closed on suspend")
		}
		if err := h.mgr.SuspendSession(h.ctx, sess.ID, "again"); err != nil {
			t.Fatalf("idempotent SuspendSession err = %v", err)
		}
		expectNoEvent(t, events, 80*time.Millisecond)
		still := waitState(t, h.st, sess.ID, store.SessionStateSuspended)
		if still.Reason != "client_suspend" {
			t.Fatalf("idempotent suspend changed reason to %q", still.Reason)
		}

		if err := h.mgr.CloseSession(h.ctx, sess.ID, "done"); err != nil {
			t.Fatalf("CloseSession: %v", err)
		}
		if err := h.mgr.SuspendSession(h.ctx, sess.ID, "x"); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("SuspendSession closed err = %v, want ErrInvalidState", err)
		}
		if err := h.mgr.SuspendSession(h.ctx, "missing-id", "x"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("SuspendSession missing err = %v, want store.ErrNotFound", err)
		}
	})

	t.Run("empty reason stored NULL and omitted", func(t *testing.T) {
		h := newHarness(t, nil, nil)
		sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateActive)
		events, unsub := h.mgr.Subscribe(sess.ID)
		defer unsub()

		if err := h.mgr.SuspendSession(h.ctx, sess.ID, ""); err != nil {
			t.Fatalf("SuspendSession: %v", err)
		}
		ev := waitEvent(t, events)
		if ev.State != store.SessionStateSuspended || ev.Reason != "" {
			t.Fatalf("suspend event = %+v", ev)
		}
		susp := waitState(t, h.st, sess.ID, store.SessionStateSuspended)
		if susp.Reason != "" {
			t.Fatalf("stored reason = %q, want empty", susp.Reason)
		}
	})

	t.Run("preparing invalid", func(t *testing.T) {
		h := newHarness(t, nil, nil)
		h.factory.setGate(make(chan struct{}))
		sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		if err := h.mgr.SuspendSession(h.ctx, sess.ID, "x"); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("SuspendSession preparing err = %v, want ErrInvalidState", err)
		}
		h.factory.openGate()
		waitState(t, h.st, sess.ID, store.SessionStateActive)
	})
}

// --- CloseSession ---

func TestCloseSessionBehavior(t *testing.T) {
	t.Run("active closes capture and is idempotent", func(t *testing.T) {
		h := newHarness(t, nil, nil)
		sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateActive)
		cap := h.factory.lastCapture()
		events, unsub := h.mgr.Subscribe(sess.ID)
		defer unsub()

		if err := h.mgr.CloseSession(h.ctx, sess.ID, "user_close"); err != nil {
			t.Fatalf("CloseSession: %v", err)
		}
		ev := waitEvent(t, events)
		if ev.Type != "state" || ev.State != store.SessionStateClosed || ev.Reason != "user_close" {
			t.Fatalf("closed event = %+v", ev)
		}
		closed := waitState(t, h.st, sess.ID, store.SessionStateClosed)
		if closed.Reason != "user_close" {
			t.Fatalf("stored reason = %q", closed.Reason)
		}
		waitFor(t, "capture Close once", func() bool { return cap.closeCalls() == 1 })

		if err := h.mgr.CloseSession(h.ctx, sess.ID, "again"); err != nil {
			t.Fatalf("second CloseSession err = %v, want nil", err)
		}
		expectNoEvent(t, events, 80*time.Millisecond)
		if cap.closeCalls() != 1 {
			t.Fatalf("second close called capture %d times", cap.closeCalls())
		}
		if err := h.mgr.CloseSession(h.ctx, "missing-id", "x"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("CloseSession missing err = %v, want store.ErrNotFound", err)
		}
	})

	t.Run("default reason closed", func(t *testing.T) {
		h := newHarness(t, nil, nil)
		sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateActive)
		events, unsub := h.mgr.Subscribe(sess.ID)
		defer unsub()
		if err := h.mgr.CloseSession(h.ctx, sess.ID, ""); err != nil {
			t.Fatalf("CloseSession: %v", err)
		}
		ev := waitEvent(t, events)
		if ev.Reason != "closed" {
			t.Fatalf("default close reason = %q, want closed", ev.Reason)
		}
		closed := waitState(t, h.st, sess.ID, store.SessionStateClosed)
		if closed.Reason != "closed" {
			t.Fatalf("stored default reason = %q, want closed", closed.Reason)
		}
	})

	t.Run("suspended closes capture", func(t *testing.T) {
		h := newHarness(t, nil, nil)
		sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateActive)
		cap := h.factory.lastCapture()
		if err := h.mgr.SuspendSession(h.ctx, sess.ID, "client_suspend"); err != nil {
			t.Fatalf("SuspendSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateSuspended)
		if err := h.mgr.CloseSession(h.ctx, sess.ID, "close_suspended"); err != nil {
			t.Fatalf("CloseSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateClosed)
		waitFor(t, "capture Close once", func() bool { return cap.closeCalls() == 1 })
	})
}

// --- Events hub ---

func TestSubscribeUnsubscribeAndClose(t *testing.T) {
	h := newHarness(t, nil, nil)
	ch1, unsub1 := h.mgr.Subscribe("s1")
	ch2, unsub2 := h.mgr.Subscribe("s1")
	if cap(ch1) != 32 {
		t.Fatalf("subscriber buffer = %d, want 32", cap(ch1))
	}

	h.mgr.emit("s1", Event{Type: "state", State: "active"})
	for _, ch := range []<-chan Event{ch1, ch2} {
		timer := time.NewTimer(testWaitTimeout)
		select {
		case ev := <-ch:
			if ev.Type != "state" || ev.State != "active" {
				t.Fatalf("event = %+v", ev)
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for emitted event")
		}
		timer.Stop()
	}

	unsub1()
	unsub1() // idempotent
	if _, ok := <-ch1; ok {
		t.Fatalf("unsubscribed channel still open")
	}
	h.mgr.emit("s1", Event{Type: "state", State: "suspended", Reason: "udp_inactivity"})
	timer := time.NewTimer(testWaitTimeout)
	select {
	case ev := <-ch2:
		if ev.State != "suspended" {
			t.Fatalf("ch2 event = %+v", ev)
		}
	case <-timer.C:
		t.Fatalf("ch2 did not receive event")
	}
	timer.Stop()

	// Non-blocking drop when buffer is full.
	chFull, unsubFull := h.mgr.Subscribe("full")
	for i := range 40 {
		h.mgr.emit("full", Event{Type: "state", State: fmt.Sprintf("s%d", i)})
	}
	if len(chFull) != 32 {
		t.Fatalf("full subscriber buffered = %d, want 32", len(chFull))
	}
	unsubFull()
	unsubFull()

	// Close closes remaining subscriber channels and is idempotent.
	mgrClosed := h.mgr
	mgrClosed.Close()
	mgrClosed.Close()
	timer = time.NewTimer(testWaitTimeout)
	select {
	case _, ok := <-ch2:
		if ok {
			t.Fatalf("ch2 still open after Close")
		}
	case <-timer.C:
		t.Fatalf("timed out waiting for ch2 closure")
	}
	timer.Stop()
	unsub2()
	unsub2()

	after, unsubAfter := mgrClosed.Subscribe("later")
	unsubAfter()
	if _, ok := <-after; ok {
		t.Fatalf("Subscribe after Close did not return closed channel")
	}
}

// --- media loop ---

func TestMediaDeliveryAndDrain(t *testing.T) {
	t.Run("active delivered suspended dropped", func(t *testing.T) {
		sink := &fakeSink{}
		h := newHarness(t, nil, sink)
		sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateActive)
		cap := h.factory.lastCapture()

		vf := capture.VideoFrame{PTSMicros: 111, Keyframe: true, Config: false, Data: []byte{1, 2, 3}}
		af := capture.AudioFrame{PTSMicros: 222, Config: true, Data: []byte{4, 5}}
		sendVideo(t, cap.videoCh, vf)
		sendAudio(t, cap.audioCh, af)
		waitFor(t, "sink receives frames", func() bool {
			v, a, _, _ := sink.snapshot()
			return len(v) == 1 && len(a) == 1
		})
		v, a, vs, as := sink.snapshot()
		if v[0].PTSMicros != vf.PTSMicros || v[0].Keyframe != vf.Keyframe || !slices.Equal(v[0].Data, vf.Data) {
			t.Fatalf("video frame mismatch: %+v", v[0])
		}
		if a[0].PTSMicros != af.PTSMicros || a[0].Config != af.Config || !slices.Equal(a[0].Data, af.Data) {
			t.Fatalf("audio frame mismatch: %+v", a[0])
		}
		if vs[0] != sess.ID || as[0] != sess.ID {
			t.Fatalf("sink session IDs = %q/%q, want %q", vs[0], as[0], sess.ID)
		}

		if err := h.mgr.SuspendSession(h.ctx, sess.ID, "client_suspend"); err != nil {
			t.Fatalf("SuspendSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateSuspended)
		sendVideo(t, cap.videoCh, capture.VideoFrame{PTSMicros: 333, Keyframe: true, Data: []byte{6}})
		sendVideo(t, cap.videoCh, capture.VideoFrame{PTSMicros: 334, Keyframe: false, Data: []byte{7}})
		sendAudio(t, cap.audioCh, capture.AudioFrame{PTSMicros: 444, Data: []byte{8}})
		sendAudio(t, cap.audioCh, capture.AudioFrame{PTSMicros: 445, Data: []byte{9}})
		v, a, _, _ = sink.snapshot()
		if len(v) != 1 || len(a) != 1 {
			t.Fatalf("suspended frames delivered: video=%d audio=%d", len(v), len(a))
		}
	})

	t.Run("nil sink drains without blocking", func(t *testing.T) {
		h := newHarness(t, nil, nil)
		sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateActive)
		cap := h.factory.lastCapture()
		sendVideo(t, cap.videoCh, capture.VideoFrame{PTSMicros: 1, Data: []byte{1}})
		sendVideo(t, cap.videoCh, capture.VideoFrame{PTSMicros: 2, Data: []byte{2}})
		sendAudio(t, cap.audioCh, capture.AudioFrame{PTSMicros: 3, Data: []byte{3}})
		sendAudio(t, cap.audioCh, capture.AudioFrame{PTSMicros: 4, Data: []byte{4}})
		// Also drain while suspended.
		if err := h.mgr.SuspendSession(h.ctx, sess.ID, "s"); err != nil {
			t.Fatalf("SuspendSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateSuspended)
		sendVideo(t, cap.videoCh, capture.VideoFrame{PTSMicros: 5, Data: []byte{5}})
		sendVideo(t, cap.videoCh, capture.VideoFrame{PTSMicros: 6, Data: []byte{6}})
	})
}

// --- input forwarding ---

func TestInputForwarding(t *testing.T) {
	h := newHarness(t, nil, nil)
	sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	waitState(t, h.st, sess.ID, store.SessionStateActive)
	cap := h.factory.lastCapture()
	ctx := context.WithValue(h.ctx, struct{}{}, "value")

	if err := h.mgr.SendTouch(ctx, sess.ID, capture.TouchMove, 7, 0.25, 0.75, 0.6); err != nil {
		t.Fatalf("SendTouch: %v", err)
	}
	if err := h.mgr.SendKey(ctx, sess.ID, 66, true, 3); err != nil {
		t.Fatalf("SendKey: %v", err)
	}
	if err := h.mgr.SendText(ctx, sess.ID, "hola mundo"); err != nil {
		t.Fatalf("SendText: %v", err)
	}
	if err := h.mgr.SendScroll(ctx, sess.ID, 0.1, 0.2, 0.3, 0.4); err != nil {
		t.Fatalf("SendScroll: %v", err)
	}

	cap.mu.Lock()
	if len(cap.touch) != 1 || cap.touch[0].ctx != ctx || cap.touch[0].action != capture.TouchMove ||
		cap.touch[0].pointerID != 7 || cap.touch[0].xNorm != 0.25 || cap.touch[0].yNorm != 0.75 || cap.touch[0].pressure != 0.6 {
		cap.mu.Unlock()
		t.Fatalf("touch call mismatch: %+v", cap.touch)
	}
	if len(cap.key) != 1 || cap.key[0].ctx != ctx || cap.key[0].keycode != 66 || !cap.key[0].down || cap.key[0].repeat != 3 {
		cap.mu.Unlock()
		t.Fatalf("key call mismatch: %+v", cap.key)
	}
	if len(cap.text) != 1 || cap.text[0].ctx != ctx || cap.text[0].text != "hola mundo" {
		cap.mu.Unlock()
		t.Fatalf("text call mismatch: %+v", cap.text)
	}
	if len(cap.scroll) != 1 || cap.scroll[0].ctx != ctx || cap.scroll[0].xNorm != 0.1 || cap.scroll[0].yNorm != 0.2 ||
		cap.scroll[0].dxNorm != 0.3 || cap.scroll[0].dyNorm != 0.4 {
		cap.mu.Unlock()
		t.Fatalf("scroll call mismatch: %+v", cap.scroll)
	}
	cap.sendErr = errors.New("send failed")
	cap.mu.Unlock()
	if err := h.mgr.SendText(ctx, sess.ID, "x"); !errors.Is(err, capSendErr(cap)) {
		t.Fatalf("SendText error = %v, want propagated error", err)
	}

	// Suspended -> ErrInvalidState.
	if err := h.mgr.SuspendSession(h.ctx, sess.ID, "suspend"); err != nil {
		t.Fatalf("SuspendSession: %v", err)
	}
	waitState(t, h.st, sess.ID, store.SessionStateSuspended)
	check := []func() error{
		func() error { return h.mgr.SendTouch(h.ctx, sess.ID, capture.TouchDown, 1, 0.5, 0.5, 0.5) },
		func() error { return h.mgr.SendKey(h.ctx, sess.ID, 4, false, 0) },
		func() error { return h.mgr.SendText(h.ctx, sess.ID, "x") },
		func() error { return h.mgr.SendScroll(h.ctx, sess.ID, 0.1, 0.2, 0.3, 0.4) },
	}
	for i, fn := range check {
		if err := fn(); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("suspended input %d err = %v, want ErrInvalidState", i, err)
		}
	}

	// Closed -> ErrInvalidState.
	if err := h.mgr.CloseSession(h.ctx, sess.ID, "done"); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	waitState(t, h.st, sess.ID, store.SessionStateClosed)
	for i, fn := range check {
		if err := fn(); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("closed input %d err = %v, want ErrInvalidState", i, err)
		}
	}

	// Missing -> ErrNotFound.
	missing := []func(string) error{
		func(id string) error { return h.mgr.SendTouch(h.ctx, id, capture.TouchDown, 1, 0.5, 0.5, 0.5) },
		func(id string) error { return h.mgr.SendKey(h.ctx, id, 4, false, 0) },
		func(id string) error { return h.mgr.SendText(h.ctx, id, "x") },
		func(id string) error { return h.mgr.SendScroll(h.ctx, id, 0.1, 0.2, 0.3, 0.4) },
	}
	for i, fn := range missing {
		if err := fn("missing-id"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("missing input %d err = %v, want store.ErrNotFound", i, err)
		}
	}
}

func capSendErr(c *fakeCapture) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sendErr
}

func TestInputWhilePreparingInvalid(t *testing.T) {
	h := newHarness(t, nil, nil)
	h.factory.setGate(make(chan struct{}))
	sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := h.mgr.SendText(h.ctx, sess.ID, "x"); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("preparing SendText err = %v, want ErrInvalidState", err)
	}
	h.factory.openGate()
	waitState(t, h.st, sess.ID, store.SessionStateActive)
}

func TestGetSessionPassthrough(t *testing.T) {
	h := newHarness(t, nil, nil)
	if _, err := h.mgr.GetSession(h.ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetSession missing err = %v, want ErrNotFound", err)
	}
	sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	waitState(t, h.st, sess.ID, store.SessionStateActive)
	got, err := h.mgr.GetSession(h.ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if got.ID != sess.ID || got.State != store.SessionStateActive {
		t.Fatalf("GetSession = %+v", got)
	}
}

// --- idle timers ---

func TestIdleTimersPauseThenStop(t *testing.T) {
	h := newHarness(t, func(c *Config) {
		c.InactivityTimeout = 5 * time.Second
		c.Grace = time.Second
		c.IdlePauseAfter = 80 * time.Millisecond
		c.IdleStopAfter = 350 * time.Millisecond
	}, nil)
	h.inst.pauseCh = make(chan string, 4)
	h.inst.stopCh = make(chan string, 4)

	sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	waitState(t, h.st, sess.ID, store.SessionStateActive)

	// While a session is active no idle action fires.
	expectNoChan(t, h.inst.pauseCh, 160*time.Millisecond, "pause while active")
	expectNoChan(t, h.inst.stopCh, 20*time.Millisecond, "stop while active")

	if err := h.mgr.CloseSession(h.ctx, sess.ID, "done"); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	waitState(t, h.st, sess.ID, store.SessionStateClosed)
	if id := waitChan(t, h.inst.pauseCh, "pause call"); id != h.instanceID {
		t.Fatalf("pause instance = %q, want %q", id, h.instanceID)
	}
	// Stop should not have happened before pause/too early.
	expectNoChan(t, h.inst.stopCh, 40*time.Millisecond, "early stop")
	if id := waitChan(t, h.inst.stopCh, "stop call"); id != h.instanceID {
		t.Fatalf("stop instance = %q, want %q", id, h.instanceID)
	}
	_, _, pauseCalls, stopCalls, events := h.inst.calls()
	if len(pauseCalls) != 1 || len(stopCalls) != 1 {
		t.Fatalf("idle calls pause=%v stop=%v, want one each", pauseCalls, stopCalls)
	}
	if !slices.Equal(events, []string{"resume", "ip", "pause", "stop"}) {
		t.Fatalf("instance call order = %v", events)
	}
	expectNoChan(t, h.inst.pauseCh, 150*time.Millisecond, "extra pause")
	expectNoChan(t, h.inst.stopCh, 10*time.Millisecond, "extra stop")
}

func TestIdleTimersNewSessionCancels(t *testing.T) {
	h := newHarness(t, func(c *Config) {
		c.MaxConcurrent = 2
		c.InactivityTimeout = 5 * time.Second
		c.Grace = time.Second
		c.IdlePauseAfter = 140 * time.Millisecond
		c.IdleStopAfter = 320 * time.Millisecond
	}, nil, "com.example.p1", "com.example.p2")
	h.inst.pauseCh = make(chan string, 4)
	h.inst.stopCh = make(chan string, 4)

	s1, err := h.mgr.CreateSession(h.ctx, h.instanceID, "com.example.p1", Capabilities{})
	if err != nil {
		t.Fatalf("CreateSession s1: %v", err)
	}
	waitState(t, h.st, s1.ID, store.SessionStateActive)
	if err := h.mgr.CloseSession(h.ctx, s1.ID, "done"); err != nil {
		t.Fatalf("CloseSession s1: %v", err)
	}
	waitState(t, h.st, s1.ID, store.SessionStateClosed)

	// New session immediately resets the idle timer.
	s2, err := h.mgr.CreateSession(h.ctx, h.instanceID, "com.example.p2", Capabilities{})
	if err != nil {
		t.Fatalf("CreateSession s2: %v", err)
	}
	waitState(t, h.st, s2.ID, store.SessionStateActive)
	expectNoChan(t, h.inst.pauseCh, 280*time.Millisecond, "pause while new session active")
	expectNoChan(t, h.inst.stopCh, 10*time.Millisecond, "stop while new session active")

	// Once the new session closes, idle timers start fresh from now.
	if err := h.mgr.CloseSession(h.ctx, s2.ID, "done"); err != nil {
		t.Fatalf("CloseSession s2: %v", err)
	}
	waitState(t, h.st, s2.ID, store.SessionStateClosed)
	waitChan(t, h.inst.pauseCh, "pause after new session")
	waitChan(t, h.inst.stopCh, "stop after new session")
	_, _, pauseCalls, stopCalls, _ := h.inst.calls()
	if len(pauseCalls) != 1 || len(stopCalls) != 1 {
		t.Fatalf("idle calls pause=%v stop=%v, want one each", pauseCalls, stopCalls)
	}
}

func TestIdleTimersDisabledAndSeparate(t *testing.T) {
	t.Run("disabled when zero", func(t *testing.T) {
		h := newHarness(t, func(c *Config) {
			c.InactivityTimeout = 5 * time.Second
			c.Grace = time.Second
			c.IdlePauseAfter = 0
			c.IdleStopAfter = 0
		}, nil)
		h.inst.pauseCh = make(chan string, 4)
		h.inst.stopCh = make(chan string, 4)
		sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateActive)
		if err := h.mgr.CloseSession(h.ctx, sess.ID, "done"); err != nil {
			t.Fatalf("CloseSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateClosed)
		expectNoChan(t, h.inst.pauseCh, 300*time.Millisecond, "pause when disabled")
		expectNoChan(t, h.inst.stopCh, 10*time.Millisecond, "stop when disabled")
	})

	t.Run("only stop enabled", func(t *testing.T) {
		h := newHarness(t, func(c *Config) {
			c.InactivityTimeout = 5 * time.Second
			c.Grace = time.Second
			c.IdlePauseAfter = 0
			c.IdleStopAfter = 80 * time.Millisecond
		}, nil)
		h.inst.stopCh = make(chan string, 4)
		sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateActive)
		if err := h.mgr.CloseSession(h.ctx, sess.ID, "done"); err != nil {
			t.Fatalf("CloseSession: %v", err)
		}
		waitChan(t, h.inst.stopCh, "stop call")
		_, _, pauseCalls, stopCalls, _ := h.inst.calls()
		if len(pauseCalls) != 0 || len(stopCalls) != 1 {
			t.Fatalf("calls pause=%v stop=%v, want pause disabled single stop", pauseCalls, stopCalls)
		}
	})

	t.Run("only pause enabled", func(t *testing.T) {
		h := newHarness(t, func(c *Config) {
			c.InactivityTimeout = 5 * time.Second
			c.Grace = time.Second
			c.IdlePauseAfter = 80 * time.Millisecond
			c.IdleStopAfter = 0
		}, nil)
		h.inst.pauseCh = make(chan string, 4)
		sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateActive)
		if err := h.mgr.CloseSession(h.ctx, sess.ID, "done"); err != nil {
			t.Fatalf("CloseSession: %v", err)
		}
		waitChan(t, h.inst.pauseCh, "pause call")
		expectNoChan(t, h.inst.stopCh, 160*time.Millisecond, "stop when disabled")
		_, _, pauseCalls, stopCalls, _ := h.inst.calls()
		if len(pauseCalls) != 1 || len(stopCalls) != 0 {
			t.Fatalf("calls pause=%v stop=%v, want single pause no stop", pauseCalls, stopCalls)
		}
	})

	t.Run("both crossed same tick prefers stop", func(t *testing.T) {
		h := newHarness(t, func(c *Config) {
			c.InactivityTimeout = 5 * time.Second
			c.Grace = time.Second
			c.IdlePauseAfter = 80 * time.Millisecond
			c.IdleStopAfter = 80 * time.Millisecond
		}, nil)
		h.inst.pauseCh = make(chan string, 4)
		h.inst.stopCh = make(chan string, 4)
		sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		waitState(t, h.st, sess.ID, store.SessionStateActive)
		if err := h.mgr.CloseSession(h.ctx, sess.ID, "done"); err != nil {
			t.Fatalf("CloseSession: %v", err)
		}
		waitChan(t, h.inst.stopCh, "stop call")
		expectNoChan(t, h.inst.pauseCh, 160*time.Millisecond, "pause when stop preferred")
		_, _, pauseCalls, stopCalls, _ := h.inst.calls()
		if len(pauseCalls) != 0 || len(stopCalls) != 1 {
			t.Fatalf("calls pause=%v stop=%v, want stop only", pauseCalls, stopCalls)
		}
	})

	t.Run("idle starts only after last session closes", func(t *testing.T) {
		h := newHarness(t, func(c *Config) {
			c.MaxConcurrent = 2
			c.InactivityTimeout = 5 * time.Second
			c.Grace = time.Second
			c.IdlePauseAfter = 80 * time.Millisecond
			c.IdleStopAfter = 0
		}, nil, "com.example.p1", "com.example.p2")
		h.inst.pauseCh = make(chan string, 4)
		s1, err := h.mgr.CreateSession(h.ctx, h.instanceID, "com.example.p1", Capabilities{})
		if err != nil {
			t.Fatalf("CreateSession s1: %v", err)
		}
		s2, err := h.mgr.CreateSession(h.ctx, h.instanceID, "com.example.p2", Capabilities{})
		if err != nil {
			t.Fatalf("CreateSession s2: %v", err)
		}
		waitState(t, h.st, s1.ID, store.SessionStateActive)
		waitState(t, h.st, s2.ID, store.SessionStateActive)
		if err := h.mgr.CloseSession(h.ctx, s1.ID, "done"); err != nil {
			t.Fatalf("CloseSession s1: %v", err)
		}
		waitState(t, h.st, s1.ID, store.SessionStateClosed)
		expectNoChan(t, h.inst.pauseCh, 200*time.Millisecond, "pause with remaining session")
		if err := h.mgr.CloseSession(h.ctx, s2.ID, "done"); err != nil {
			t.Fatalf("CloseSession s2: %v", err)
		}
		waitChan(t, h.inst.pauseCh, "pause after last session")
	})
}

// --- manager Start/Close ---

func TestStartClosesIncompleteSessionsAndCloseIsIdempotent(t *testing.T) {
	h := newHarnessBase(t, nil, nil)
	pre, err := h.st.CreateSession(h.ctx, h.instanceID, testPackage, "old-secret")
	if err != nil {
		t.Fatalf("store.CreateSession: %v", err)
	}
	if err := h.st.UpdateSessionState(h.ctx, pre.ID, store.SessionStateActive, ""); err != nil {
		t.Fatalf("UpdateSessionState: %v", err)
	}

	if err := h.mgr.Start(h.ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	closed := waitState(t, h.st, pre.ID, store.SessionStateClosed)
	if closed.Reason != "server_restart" {
		t.Fatalf("pre-existing session reason = %q, want server_restart", closed.Reason)
	}

	sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	waitState(t, h.st, sess.ID, store.SessionStateActive)
	cap := h.factory.lastCapture()
	if cap == nil {
		t.Fatalf("capture missing")
	}

	done := make(chan struct{})
	go func() {
		h.mgr.Close()
		close(done)
	}()
	timer := time.NewTimer(testWaitTimeout)
	select {
	case <-done:
	case <-timer.C:
		t.Fatalf("Close did not return")
	}
	timer.Stop()
	h.mgr.Close()
	if cap.closeCalls() < 1 {
		t.Fatalf("capture Close calls = %d, want >= 1", cap.closeCalls())
	}
}

func TestManagerCloseCancelsBlockedActivation(t *testing.T) {
	h := newHarness(t, nil, nil)
	gate := make(chan struct{})
	h.factory.setGate(gate)
	sess, err := h.mgr.CreateSession(h.ctx, h.instanceID, testPackage, Capabilities{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	waitFor(t, "capture Start called", func() bool { return len(h.factory.startCalls()) == 1 })

	done := make(chan struct{})
	go func() {
		h.mgr.Close()
		close(done)
	}()
	timer := time.NewTimer(testWaitTimeout)
	select {
	case <-done:
	case <-timer.C:
		t.Fatalf("Close blocked on activation")
	}
	timer.Stop()

	if len(h.factory.captured()) != 0 {
		t.Fatalf("capture created after shutdown cancellation")
	}
	if _, err := h.mgr.GetSession(h.ctx, sess.ID); err != nil {
		t.Fatalf("GetSession after Close: %v", err)
	}
	// Unblock the factory gate for cleanup paths, though activation already returned.
	select {
	case <-gate:
	default:
		close(gate)
	}
}
