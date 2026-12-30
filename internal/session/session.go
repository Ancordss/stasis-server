// Package session implements the App Session lifecycle, capability negotiation,
// the event hub, capture orchestration, inactivity/grace timers and Instance
// idle timers.
package session

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"stasis.local/server/internal/capture"
	"stasis.local/server/internal/config"
	"stasis.local/server/internal/store"
)

var (
	// ErrAlreadyExists indicates that an App Session already exists for the package.
	ErrAlreadyExists = errors.New("session: session already exists")
	// ErrMaxConcurrent indicates that the maximum concurrent sessions per
	// Instance was reached.
	ErrMaxConcurrent = errors.New("session: max concurrent sessions reached")
	// ErrInvalidCapabilities indicates that no profile satisfies the capabilities.
	ErrInvalidCapabilities = errors.New("session: invalid capabilities")
	// ErrInvalidState indicates that the operation is not valid for the current state.
	ErrInvalidState = errors.New("session: invalid state")
	// ErrNotStarted indicates that the Manager has not been started yet.
	ErrNotStarted = errors.New("session: manager not started")
)

// SessionExistsError identifies the existing App Session for the same package.
type SessionExistsError struct {
	ID string
}

// Error returns a descriptive message with the existing identifier.
func (e *SessionExistsError) Error() string {
	return fmt.Sprintf("session: session already exists: %s", e.ID)
}

// Unwrap allows checking errors.Is(err, ErrAlreadyExists).
func (e *SessionExistsError) Unwrap() error {
	return ErrAlreadyExists
}

// Capabilities describes the limits requested by the client.
type Capabilities struct {
	MaxWidth       int      `json:"max_width,omitempty"`
	MaxHeight      int      `json:"max_height,omitempty"`
	MaxFPS         int      `json:"max_fps,omitempty"`
	VideoCodecs    []string `json:"video_codecs,omitempty"`
	AudioCodecs    []string `json:"audio_codecs,omitempty"`
	MaxBitrateKbps int      `json:"max_bitrate_kbps,omitempty"`
	Orientation    string   `json:"orientation,omitempty"`
}

// Params are the streaming parameters negotiated for an App Session.
type Params struct {
	Width            int    `json:"width"`
	Height           int    `json:"height"`
	DPI              int    `json:"dpi"`
	FPS              int    `json:"fps"`
	VideoCodec       string `json:"video_codec"`
	VideoBitrateKbps int    `json:"video_bitrate_kbps"`
	AudioCodec       string `json:"audio_codec"`
}

// Event is a state event emitted by the App Session hub.
type Event struct {
	Type   string  `json:"type"`
	State  string  `json:"state,omitempty"`
	Reason string  `json:"reason,omitempty"`
	Params *Params `json:"params,omitempty"`
}

// Config configures the session Manager limits and timers.
type Config struct {
	MaxConcurrent     int
	Grace             time.Duration
	InactivityTimeout time.Duration
	IdlePauseAfter    time.Duration
	IdleStopAfter     time.Duration
	Profiles          map[string]config.Profile
}

// Store is the persistence used by the Manager.
type Store interface {
	GetApp(ctx context.Context, instanceID, pkg string) (store.App, error)
	CreateSession(ctx context.Context, instanceID, pkg, secret string) (store.Session, error)
	GetSession(ctx context.Context, id string) (store.Session, error)
	UpdateSessionState(ctx context.Context, id, state, reason string) error
	UpdateSessionParams(ctx context.Context, id string, width, height, dpi, fps, videoBitrate int, videoCodec, audioCodec string) error
	ListActiveSessions(ctx context.Context, instanceID string) ([]store.Session, error)
	CloseIncompleteSessions(ctx context.Context) error
}

// Instances is the Instance manager used to wake, pause and stop.
type Instances interface {
	GetInstance(ctx context.Context, id string) (store.Instance, error)
	ResumeInstance(ctx context.Context, id string) (store.Instance, error)
	ContainerIP(ctx context.Context, id string) (string, error)
	PauseInstance(ctx context.Context, id string) (store.Instance, error)
	StopInstance(ctx context.Context, id string) (store.Instance, error)
}

// CaptureSession is an active video/audio/input capture session.
type CaptureSession interface {
	Video() <-chan capture.VideoFrame
	Audio() <-chan capture.AudioFrame
	SendTouch(ctx context.Context, action capture.TouchAction, pointerID uint64, xNorm, yNorm, pressure float64) error
	SendKey(ctx context.Context, keycode int32, down bool, repeat uint16) error
	SendText(ctx context.Context, text string) error
	SendScroll(ctx context.Context, xNorm, yNorm, dxNorm, dyNorm float64) error
	Err() error
	Done() <-chan struct{}
	Close() error
}

// CaptureFactory creates a CaptureSession for the given spec and host.
type CaptureFactory interface {
	Start(ctx context.Context, spec capture.Spec, host string) (CaptureSession, error)
}

// MediaSink receives media frames from active sessions.
type MediaSink interface {
	HandleVideo(sessionID string, frame capture.VideoFrame)
	HandleAudio(sessionID string, frame capture.AudioFrame)
}

const subscriberBuffer = 32

type subscriber struct {
	ch     chan Event
	closed bool
}

type runtimeSession struct {
	id           string
	instanceID   string
	packageName  string
	state        string
	params       Params
	capture      CaptureSession
	lastActivity time.Time
	suspendedAt  time.Time
}

type idleState struct {
	since       time.Time
	pausedDone  bool
	stoppedDone bool
}

// Manager coordinates App Sessions and inactivity and idle timers.
type Manager struct {
	cfg       Config
	st        Store
	instances Instances
	captures  CaptureFactory
	media     MediaSink

	createMu sync.Mutex

	mu        sync.Mutex
	started   bool
	closed    bool
	closeOnce sync.Once
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	sessions  map[string]*runtimeSession
	idle      map[string]*idleState

	subMu     sync.Mutex
	subs      map[string]map[*subscriber]struct{}
	subClosed bool
}

// New validates the configuration and builds a Manager. Does not require Start.
func New(cfg Config, st Store, instances Instances, captures CaptureFactory, media MediaSink) (*Manager, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	if st == nil {
		return nil, errors.New("session: store is nil")
	}
	if instances == nil {
		return nil, errors.New("session: instances is nil")
	}
	if captures == nil {
		return nil, errors.New("session: captures is nil")
	}

	profiles := make(map[string]config.Profile, len(cfg.Profiles))
	for name, p := range cfg.Profiles {
		profiles[name] = p
	}
	cfg.Profiles = profiles

	return &Manager{
		cfg:       cfg,
		st:        st,
		instances: instances,
		captures:  captures,
		media:     media,
		sessions:  make(map[string]*runtimeSession),
		idle:      make(map[string]*idleState),
		subs:      make(map[string]map[*subscriber]struct{}),
	}, nil
}

func validateConfig(cfg Config) error {
	if cfg.MaxConcurrent < 1 {
		return fmt.Errorf("session: max_concurrent must be >= 1, got %d", cfg.MaxConcurrent)
	}
	if cfg.Grace <= 0 {
		return fmt.Errorf("session: grace must be positive, got %s", cfg.Grace)
	}
	if cfg.InactivityTimeout <= 0 {
		return fmt.Errorf("session: inactivity_timeout must be positive, got %s", cfg.InactivityTimeout)
	}
	if cfg.IdlePauseAfter < 0 {
		return fmt.Errorf("session: idle_pause_after must be >= 0, got %s", cfg.IdlePauseAfter)
	}
	if cfg.IdleStopAfter < 0 {
		return fmt.Errorf("session: idle_stop_after must be >= 0, got %s", cfg.IdleStopAfter)
	}
	if cfg.IdlePauseAfter > 0 && cfg.IdleStopAfter > 0 && cfg.IdleStopAfter < cfg.IdlePauseAfter {
		return fmt.Errorf("session: idle_stop_after (%s) must be >= idle_pause_after (%s)", cfg.IdleStopAfter, cfg.IdlePauseAfter)
	}
	if len(cfg.Profiles) == 0 {
		return errors.New("session: profiles must not be empty")
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Profiles)) {
		p := cfg.Profiles[name]
		if p.Width <= 0 {
			return fmt.Errorf("session: profile %q width must be positive, got %d", name, p.Width)
		}
		if p.Height <= 0 {
			return fmt.Errorf("session: profile %q height must be positive, got %d", name, p.Height)
		}
		if p.DPI <= 0 {
			return fmt.Errorf("session: profile %q dpi must be positive, got %d", name, p.DPI)
		}
		if p.FPS <= 0 {
			return fmt.Errorf("session: profile %q fps must be positive, got %d", name, p.FPS)
		}
		switch p.VideoCodec {
		case "h264", "hevc":
		default:
			return fmt.Errorf("session: profile %q video_codec must be \"h264\" or \"hevc\", got %q", name, p.VideoCodec)
		}
		if p.VideoBitrateKbps <= 0 {
			return fmt.Errorf("session: profile %q video_bitrate_kbps must be positive, got %d", name, p.VideoBitrateKbps)
		}
		if p.AudioCodec != "aac" {
			return fmt.Errorf("session: profile %q audio_codec must be \"aac\", got %q", name, p.AudioCodec)
		}
	}
	return nil
}

// Start closes incomplete sessions from previous runs and starts the internal
// context and the timers loop. Non-blocking.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrInvalidState
	}
	if m.started {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()

	if err := m.st.CloseIncompleteSessions(ctx); err != nil {
		return fmt.Errorf("session: close incomplete sessions: %w", err)
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrInvalidState
	}
	if m.started {
		m.mu.Unlock()
		return nil
	}
	internalCtx, cancel := context.WithCancel(context.Background())
	m.ctx = internalCtx
	m.cancel = cancel
	m.started = true
	interval := tickInterval(m.cfg)
	m.wg.Add(1)
	m.mu.Unlock()

	go m.timerLoop(internalCtx, interval)
	return nil
}

func tickInterval(cfg Config) time.Duration {
	var min time.Duration
	for _, d := range []time.Duration{cfg.InactivityTimeout, cfg.Grace, cfg.IdlePauseAfter, cfg.IdleStopAfter} {
		if d > 0 && (min == 0 || d < min) {
			min = d
		}
	}
	if min == 0 {
		min = 250 * time.Millisecond
	}
	if min < 10*time.Millisecond {
		return 10 * time.Millisecond
	}
	if min > 250*time.Millisecond {
		return 250 * time.Millisecond
	}
	return min
}

// Close cancels the internal context, closes active captures, waits for the
// goroutines and closes subscriber channels. It is idempotent.
func (m *Manager) Close() {
	m.closeOnce.Do(func() {
		m.mu.Lock()
		m.closed = true
		cancel := m.cancel
		caps := make([]CaptureSession, 0, len(m.sessions))
		for _, rs := range m.sessions {
			if rs.capture != nil {
				caps = append(caps, rs.capture)
			}
		}
		m.mu.Unlock()

		if cancel != nil {
			cancel()
		}
		for _, cs := range caps {
			if cs == nil {
				continue
			}
			if err := cs.Close(); err != nil {
				slog.Warn("session: close capture during shutdown failed", "err", err)
			}
		}

		m.wg.Wait()

		m.mu.Lock()
		m.sessions = make(map[string]*runtimeSession)
		m.idle = make(map[string]*idleState)
		m.mu.Unlock()

		m.subMu.Lock()
		m.subClosed = true
		for sessionID, set := range m.subs {
			for sub := range set {
				if !sub.closed {
					sub.closed = true
					close(sub.ch)
				}
			}
			delete(m.subs, sessionID)
		}
		m.subMu.Unlock()
	})
}

// CreateSession creates an App Session in preparing state and triggers its
// asynchronous activation.
func (m *Manager) CreateSession(ctx context.Context, instanceID, packageName string, caps Capabilities) (store.Session, error) {
	m.mu.Lock()
	started, closed, internalCtx := m.started, m.closed, m.ctx
	m.mu.Unlock()
	if !started {
		return store.Session{}, ErrNotStarted
	}
	if closed {
		return store.Session{}, ErrInvalidState
	}
	if strings.TrimSpace(instanceID) == "" {
		return store.Session{}, errors.New("session: instance_id must not be empty")
	}
	if strings.TrimSpace(packageName) == "" {
		return store.Session{}, errors.New("session: package must not be empty")
	}

	m.createMu.Lock()
	defer m.createMu.Unlock()

	m.mu.Lock()
	started, closed, internalCtx = m.started, m.closed, m.ctx
	m.mu.Unlock()
	if !started {
		return store.Session{}, ErrNotStarted
	}
	if closed {
		return store.Session{}, ErrInvalidState
	}

	if _, err := m.st.GetApp(ctx, instanceID, packageName); err != nil {
		return store.Session{}, err
	}

	active, err := m.st.ListActiveSessions(ctx, instanceID)
	if err != nil {
		return store.Session{}, fmt.Errorf("session: list active sessions: %w", err)
	}
	for _, existing := range active {
		if existing.Package == packageName {
			return store.Session{}, &SessionExistsError{ID: existing.ID}
		}
	}
	if len(active) >= m.cfg.MaxConcurrent {
		return store.Session{}, ErrMaxConcurrent
	}

	params, err := m.selectProfile(caps)
	if err != nil {
		return store.Session{}, err
	}

	secret, err := newSecret()
	if err != nil {
		return store.Session{}, err
	}

	created, err := m.st.CreateSession(ctx, instanceID, packageName, secret)
	if err != nil {
		return store.Session{}, fmt.Errorf("session: create session: %w", err)
	}
	if err := m.st.UpdateSessionParams(ctx, created.ID, params.Width, params.Height, params.DPI, params.FPS, params.VideoBitrateKbps, params.VideoCodec, params.AudioCodec); err != nil {
		_ = m.st.UpdateSessionState(ctx, created.ID, store.SessionStateClosed, "internal_error")
		return store.Session{}, fmt.Errorf("session: update params: %w", err)
	}

	now := time.Now()
	rs := &runtimeSession{
		id:           created.ID,
		instanceID:   instanceID,
		packageName:  packageName,
		state:        store.SessionStatePreparing,
		params:       params,
		lastActivity: now,
	}

	m.mu.Lock()
	if m.closed || internalCtx.Err() != nil || !m.started {
		delete(m.sessions, created.ID)
		m.mu.Unlock()
		return store.Session{}, ErrInvalidState
	}
	m.sessions[created.ID] = rs
	delete(m.idle, instanceID)

	current, err := m.st.GetSession(ctx, created.ID)
	if err != nil {
		delete(m.sessions, created.ID)
		m.markIdleLocked(instanceID, time.Now())
		if !m.closed {
			_ = m.st.UpdateSessionState(ctx, created.ID, store.SessionStateClosed, "internal_error")
		}
		m.mu.Unlock()
		return store.Session{}, fmt.Errorf("session: read created session: %w", err)
	}
	m.wg.Add(1)
	m.mu.Unlock()

	go m.activate(internalCtx, rs)
	return current, nil
}

func newSecret() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("session: generate secret: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func capsEmpty(caps Capabilities) bool {
	return caps.MaxWidth == 0 &&
		caps.MaxHeight == 0 &&
		caps.MaxFPS == 0 &&
		len(caps.VideoCodecs) == 0 &&
		len(caps.AudioCodecs) == 0 &&
		caps.MaxBitrateKbps == 0 &&
		caps.Orientation == ""
}

func profileCompatible(p config.Profile, caps Capabilities) bool {
	if caps.MaxWidth != 0 && p.Width > caps.MaxWidth {
		return false
	}
	if caps.MaxHeight != 0 && p.Height > caps.MaxHeight {
		return false
	}
	if caps.MaxFPS != 0 && p.FPS > caps.MaxFPS {
		return false
	}
	if len(caps.VideoCodecs) > 0 && !slices.Contains(caps.VideoCodecs, p.VideoCodec) {
		return false
	}
	if len(caps.AudioCodecs) > 0 && !slices.Contains(caps.AudioCodecs, p.AudioCodec) {
		return false
	}
	if caps.MaxBitrateKbps != 0 && p.VideoBitrateKbps > caps.MaxBitrateKbps {
		return false
	}
	return true
}

func compareQuality(a, b config.Profile) int {
	areaA := int64(a.Width) * int64(a.Height)
	areaB := int64(b.Width) * int64(b.Height)
	switch {
	case areaA > areaB:
		return 1
	case areaA < areaB:
		return -1
	}
	switch {
	case a.FPS > b.FPS:
		return 1
	case a.FPS < b.FPS:
		return -1
	}
	switch {
	case a.VideoBitrateKbps > b.VideoBitrateKbps:
		return 1
	case a.VideoBitrateKbps < b.VideoBitrateKbps:
		return -1
	}
	return 0
}

func (m *Manager) selectProfile(caps Capabilities) (Params, error) {
	names := slices.Sorted(maps.Keys(m.cfg.Profiles))
	type candidate struct {
		name string
		p    config.Profile
	}
	var candidates []candidate
	for _, name := range names {
		p := m.cfg.Profiles[name]
		if profileCompatible(p, caps) {
			candidates = append(candidates, candidate{name: name, p: p})
		}
	}
	if len(candidates) == 0 {
		return Params{}, fmt.Errorf("%w: no profile satisfies capabilities %+v", ErrInvalidCapabilities, caps)
	}

	empty := capsEmpty(caps)
	chosen := candidates[0]
	for _, c := range candidates[1:] {
		cmp := compareQuality(c.p, chosen.p)
		if empty {
			if cmp < 0 {
				chosen = c
			}
		} else if cmp > 0 {
			chosen = c
		}
	}

	p := chosen.p
	return Params{
		Width:            p.Width,
		Height:           p.Height,
		DPI:              p.DPI,
		FPS:              p.FPS,
		VideoCodec:       p.VideoCodec,
		VideoBitrateKbps: p.VideoBitrateKbps,
		AudioCodec:       p.AudioCodec,
	}, nil
}

func (m *Manager) activate(ctx context.Context, rs *runtimeSession) {
	defer m.wg.Done()

	if _, err := m.instances.ResumeInstance(ctx, rs.instanceID); err != nil {
		m.failActivation(ctx, rs, "instance_error", err)
		return
	}
	host, err := m.instances.ContainerIP(ctx, rs.instanceID)
	if err != nil {
		m.failActivation(ctx, rs, "instance_error", err)
		return
	}
	spec := capture.Spec{
		Package:          rs.packageName,
		Width:            rs.params.Width,
		Height:           rs.params.Height,
		DPI:              rs.params.DPI,
		FPS:              rs.params.FPS,
		VideoCodec:       rs.params.VideoCodec,
		VideoBitrateKbps: rs.params.VideoBitrateKbps,
		AudioCodec:       rs.params.AudioCodec,
	}
	cs, err := m.captures.Start(ctx, spec, host)
	if err != nil {
		m.failActivation(ctx, rs, "capture_failed", err)
		return
	}

	m.mu.Lock()
	if ctx.Err() != nil || m.closed || m.sessions[rs.id] != rs || rs.state != store.SessionStatePreparing {
		m.mu.Unlock()
		if err := cs.Close(); err != nil {
			slog.Warn("session: close capture for already closed session failed", "session_id", rs.id, "err", err)
		}
		return
	}
	if err := m.st.UpdateSessionState(ctx, rs.id, store.SessionStateActive, ""); err != nil {
		m.mu.Unlock()
		if closeErr := cs.Close(); closeErr != nil {
			slog.Warn("session: close capture after state update failure failed", "session_id", rs.id, "err", closeErr)
		}
		m.failActivation(ctx, rs, "capture_failed", err)
		return
	}
	rs.capture = cs
	rs.state = store.SessionStateActive
	rs.lastActivity = time.Now()
	paramsCopy := rs.params
	m.wg.Add(2)
	go m.mediaLoop(ctx, rs, cs)
	go m.monitorCapture(ctx, rs, cs)
	m.emit(rs.id, Event{Type: "state", State: store.SessionStateActive, Params: &paramsCopy})
	m.mu.Unlock()
}

func (m *Manager) failActivation(ctx context.Context, rs *runtimeSession, reason string, cause error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || ctx.Err() != nil || m.sessions[rs.id] != rs || rs.state != store.SessionStatePreparing {
		return
	}
	if cause != nil {
		slog.Warn("session: activation failed", "session_id", rs.id, "instance_id", rs.instanceID, "reason", reason, "err", cause)
	}
	rs.state = store.SessionStateClosed
	storeErr := m.st.UpdateSessionState(ctx, rs.id, store.SessionStateClosed, reason)
	delete(m.sessions, rs.id)
	m.markIdleLocked(rs.instanceID, time.Now())
	if storeErr != nil {
		slog.Warn("session: mark failed activation closed failed", "session_id", rs.id, "err", storeErr)
	}
	m.emit(rs.id, Event{Type: "state", State: store.SessionStateClosed, Reason: reason})
}

func (m *Manager) mediaLoop(ctx context.Context, rs *runtimeSession, cs CaptureSession) {
	defer m.wg.Done()
	videoCh := cs.Video()
	audioCh := cs.Audio()
	done := cs.Done()
	lastLog := time.Now()
	var videoFrames, audioFrames, keyframes, videoBytes int
	flushStats := func() {
		elapsed := time.Since(lastLog)
		if elapsed <= 0 || (videoFrames == 0 && audioFrames == 0) {
			return
		}
		avgBytes := 0
		if videoFrames > 0 {
			avgBytes = videoBytes / videoFrames
		}
		slog.Debug("session: capture media rate",
			"session_id", rs.id,
			"package", rs.packageName,
			"window_s", elapsed.Seconds(),
			"video_fps", float64(videoFrames)/elapsed.Seconds(),
			"audio_fps", float64(audioFrames)/elapsed.Seconds(),
			"keyframes", keyframes,
			"avg_video_bytes", avgBytes,
		)
		lastLog = time.Now()
		videoFrames, audioFrames, keyframes, videoBytes = 0, 0, 0, 0
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case frame, ok := <-videoCh:
			if !ok {
				videoCh = nil
				continue
			}
			videoFrames++
			videoBytes += len(frame.Data)
			if frame.Keyframe {
				keyframes++
			}
			if time.Since(lastLog) >= 5*time.Second {
				flushStats()
			}
			if m.media != nil && m.isActive(rs) {
				m.media.HandleVideo(rs.id, frame)
			}
		case frame, ok := <-audioCh:
			if !ok {
				audioCh = nil
				continue
			}
			audioFrames++
			if time.Since(lastLog) >= 5*time.Second {
				flushStats()
			}
			if m.media != nil && m.isActive(rs) {
				m.media.HandleAudio(rs.id, frame)
			}
		}
	}
}

func (m *Manager) isActive(rs *runtimeSession) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.closed && m.sessions[rs.id] == rs && rs.state == store.SessionStateActive
}

func (m *Manager) monitorCapture(ctx context.Context, rs *runtimeSession, cs CaptureSession) {
	defer m.wg.Done()
	select {
	case <-cs.Done():
	case <-ctx.Done():
		return
	}
	if ctx.Err() != nil {
		return
	}
	reason := "capture_ended"
	if err := cs.Err(); err != nil {
		reason = "capture_failed"
	}
	if err := m.closeRuntime(ctx, rs, "", reason); err != nil {
		slog.Warn("session: close after capture end failed", "session_id", rs.id, "reason", reason, "err", err)
	}
}

// closeRuntime transitions a runtime session to closed, closes its capture,
// updates the store, clears the runtime and emits the closed event. Empty
// expectedState accepts any non-closed state.
func (m *Manager) closeRuntime(ctx context.Context, rs *runtimeSession, expectedState, reason string) error {
	m.mu.Lock()
	if m.closed || m.sessions[rs.id] != rs || rs.state == store.SessionStateClosed {
		m.mu.Unlock()
		return nil
	}
	if expectedState != "" && rs.state != expectedState {
		m.mu.Unlock()
		return nil
	}
	rs.state = store.SessionStateClosed
	cs := rs.capture
	rs.capture = nil
	instID := rs.instanceID
	m.mu.Unlock()

	if cs != nil {
		if err := cs.Close(); err != nil {
			slog.Warn("session: close capture failed", "session_id", rs.id, "err", err)
		}
	}

	m.mu.Lock()
	var storeErr error
	shutdown := m.closed
	if !shutdown {
		storeErr = m.st.UpdateSessionState(ctx, rs.id, store.SessionStateClosed, reason)
	}
	if m.sessions[rs.id] == rs {
		delete(m.sessions, rs.id)
		m.markIdleLocked(instID, time.Now())
	}
	m.mu.Unlock()

	if !shutdown {
		m.emit(rs.id, Event{Type: "state", State: store.SessionStateClosed, Reason: reason})
	}
	if storeErr != nil {
		return storeErr
	}
	return nil
}

func (m *Manager) markIdleLocked(instanceID string, now time.Time) {
	for _, other := range m.sessions {
		if other.instanceID == instanceID && other.state != store.SessionStateClosed {
			return
		}
	}
	m.idle[instanceID] = &idleState{since: now}
}

func (m *Manager) timerLoop(ctx context.Context, interval time.Duration) {
	defer m.wg.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			m.tick(ctx, now)
		}
	}
}

type idleAction struct {
	instanceID string
	stop       bool
	state      *idleState
}

func (m *Manager) tick(ctx context.Context, now time.Time) {
	if ctx.Err() != nil {
		return
	}

	// 1. Suspend by inactivity and collect sessions whose grace expired.
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	for _, rs := range m.sessions {
		if rs.state == store.SessionStateActive && now.Sub(rs.lastActivity) >= m.cfg.InactivityTimeout {
			const reason = "udp_inactivity"
			if err := m.st.UpdateSessionState(ctx, rs.id, store.SessionStateSuspended, reason); err != nil {
				slog.Warn("session: suspend by inactivity failed", "session_id", rs.id, "err", err)
				continue
			}
			rs.state = store.SessionStateSuspended
			rs.suspendedAt = now
			m.emit(rs.id, Event{Type: "state", State: store.SessionStateSuspended, Reason: reason})
		}
	}
	var toClose []*runtimeSession
	for _, rs := range m.sessions {
		if rs.state == store.SessionStateSuspended && now.Sub(rs.suspendedAt) >= m.cfg.Grace {
			toClose = append(toClose, rs)
		}
	}
	m.mu.Unlock()

	for _, rs := range toClose {
		if ctx.Err() != nil {
			return
		}
		if err := m.closeRuntime(ctx, rs, store.SessionStateSuspended, "grace_expired"); err != nil {
			slog.Warn("session: close by grace expiry failed", "session_id", rs.id, "err", err)
		}
	}

	// 2. Idle timers per Instance.
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	busy := make(map[string]bool)
	for _, rs := range m.sessions {
		if rs.state != store.SessionStateClosed {
			busy[rs.instanceID] = true
		}
	}
	var actions []idleAction
	for instanceID, state := range m.idle {
		if busy[instanceID] {
			delete(m.idle, instanceID)
			continue
		}
		elapsed := now.Sub(state.since)
		if m.cfg.IdleStopAfter > 0 && !state.stoppedDone && elapsed >= m.cfg.IdleStopAfter {
			state.stoppedDone = true
			state.pausedDone = true
			actions = append(actions, idleAction{instanceID: instanceID, stop: true, state: state})
		} else if m.cfg.IdlePauseAfter > 0 && !state.pausedDone && elapsed >= m.cfg.IdlePauseAfter {
			state.pausedDone = true
			actions = append(actions, idleAction{instanceID: instanceID, stop: false, state: state})
		}
	}
	m.mu.Unlock()

	for _, action := range actions {
		m.mu.Lock()
		current := m.idle[action.instanceID]
		ok := current == action.state && !m.closed && ctx.Err() == nil
		m.mu.Unlock()
		if !ok {
			continue
		}
		if action.stop {
			if _, err := m.instances.StopInstance(ctx, action.instanceID); err != nil && ctx.Err() == nil {
				slog.Warn("session: idle stop instance failed", "instance_id", action.instanceID, "err", err)
			}
		} else {
			if _, err := m.instances.PauseInstance(ctx, action.instanceID); err != nil && ctx.Err() == nil {
				slog.Warn("session: idle pause instance failed", "instance_id", action.instanceID, "err", err)
			}
		}
	}
}

// GetSession returns the persisted session by identifier.
func (m *Manager) GetSession(ctx context.Context, id string) (store.Session, error) {
	return m.st.GetSession(ctx, id)
}

// CloseSession closes an App Session immediately without grace.
func (m *Manager) CloseSession(ctx context.Context, id, reason string) error {
	if reason == "" {
		reason = "closed"
	}

	m.mu.Lock()
	rs := m.sessions[id]
	if rs != nil {
		if rs.state == store.SessionStateClosed {
			m.mu.Unlock()
			return nil
		}
		m.mu.Unlock()
		return m.closeRuntime(ctx, rs, "", reason)
	}
	sst, err := m.st.GetSession(ctx, id)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	if sst.State == store.SessionStateClosed {
		m.mu.Unlock()
		return nil
	}
	var storeErr error
	shutdown := m.closed
	if !shutdown {
		storeErr = m.st.UpdateSessionState(ctx, id, store.SessionStateClosed, reason)
	}
	busy := false
	for _, other := range m.sessions {
		if other.instanceID == sst.InstanceID && other.state != store.SessionStateClosed {
			busy = true
			break
		}
	}
	if !busy {
		m.idle[sst.InstanceID] = &idleState{since: time.Now()}
	}
	m.mu.Unlock()

	if !shutdown {
		m.emit(id, Event{Type: "state", State: store.SessionStateClosed, Reason: reason})
	}
	return storeErr
}

// SuspendSession suspends an active App Session retaining its capture.
func (m *Manager) SuspendSession(ctx context.Context, id, reason string) error {
	if _, err := m.st.GetSession(ctx, id); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	rs := m.sessions[id]
	if rs == nil {
		return ErrInvalidState
	}
	switch rs.state {
	case store.SessionStatePreparing, store.SessionStateClosed:
		return ErrInvalidState
	case store.SessionStateSuspended:
		return nil
	case store.SessionStateActive:
		if err := m.st.UpdateSessionState(ctx, id, store.SessionStateSuspended, reason); err != nil {
			return err
		}
		rs.state = store.SessionStateSuspended
		rs.suspendedAt = time.Now()
		m.emit(id, Event{Type: "state", State: store.SessionStateSuspended, Reason: reason})
		return nil
	default:
		return ErrInvalidState
	}
}

// NoteActivity records activity on an active session or reactivates it if it
// was suspended within grace.
func (m *Manager) NoteActivity(ctx context.Context, id string) error {
	m.mu.Lock()
	rs := m.sessions[id]
	if rs != nil {
		switch rs.state {
		case store.SessionStateActive:
			rs.lastActivity = time.Now()
			m.mu.Unlock()
			return nil
		case store.SessionStatePreparing:
			m.mu.Unlock()
			return nil
		case store.SessionStateSuspended:
			if err := m.st.UpdateSessionState(ctx, id, store.SessionStateActive, ""); err != nil {
				m.mu.Unlock()
				return err
			}
			rs.state = store.SessionStateActive
			rs.lastActivity = time.Now()
			rs.suspendedAt = time.Time{}
			paramsCopy := rs.params
			m.emit(id, Event{Type: "state", State: store.SessionStateActive, Params: &paramsCopy})
			m.mu.Unlock()
			return nil
		default:
			m.mu.Unlock()
			return ErrInvalidState
		}
	}
	m.mu.Unlock()

	if _, err := m.st.GetSession(ctx, id); err != nil {
		return err
	}
	return ErrInvalidState
}

// Subscribe registers an event subscriber for the App Session and returns
// the channel and an idempotent unsubscribe function.
func (m *Manager) Subscribe(sessionID string) (<-chan Event, func()) {
	sub := &subscriber{ch: make(chan Event, subscriberBuffer)}
	m.subMu.Lock()
	if m.subClosed {
		sub.closed = true
		close(sub.ch)
		m.subMu.Unlock()
		return sub.ch, func() {}
	}
	set := m.subs[sessionID]
	if set == nil {
		set = make(map[*subscriber]struct{})
		m.subs[sessionID] = set
	}
	set[sub] = struct{}{}
	m.subMu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			m.subMu.Lock()
			if current, ok := m.subs[sessionID]; ok {
				if _, exists := current[sub]; exists {
					delete(current, sub)
					if len(current) == 0 {
						delete(m.subs, sessionID)
					}
				}
			}
			if !sub.closed {
				sub.closed = true
				close(sub.ch)
			}
			m.subMu.Unlock()
		})
	}
	return sub.ch, unsubscribe
}

func (m *Manager) emit(sessionID string, ev Event) {
	ev.Type = "state"
	m.subMu.Lock()
	defer m.subMu.Unlock()
	for sub := range m.subs[sessionID] {
		if sub.closed {
			continue
		}
		select {
		case sub.ch <- ev:
		default:
		}
	}
}

func (m *Manager) captureForInput(ctx context.Context, sessionID string) (CaptureSession, error) {
	m.mu.Lock()
	rs := m.sessions[sessionID]
	if rs == nil {
		m.mu.Unlock()
		if _, err := m.st.GetSession(ctx, sessionID); err != nil {
			return nil, err
		}
		return nil, ErrInvalidState
	}
	cs := rs.capture
	state := rs.state
	m.mu.Unlock()
	if state != store.SessionStateActive || cs == nil {
		return nil, ErrInvalidState
	}
	return cs, nil
}

// SendTouch forwards a touch event to the active session's capture.
func (m *Manager) SendTouch(ctx context.Context, sessionID string, action capture.TouchAction, pointerID uint64, xNorm, yNorm, pressure float64) error {
	cs, err := m.captureForInput(ctx, sessionID)
	if err != nil {
		return err
	}
	return cs.SendTouch(ctx, action, pointerID, xNorm, yNorm, pressure)
}

// SendKey forwards a keyboard event to the active session's capture.
func (m *Manager) SendKey(ctx context.Context, sessionID string, keycode int32, down bool, repeat uint16) error {
	cs, err := m.captureForInput(ctx, sessionID)
	if err != nil {
		return err
	}
	return cs.SendKey(ctx, keycode, down, repeat)
}

// SendText forwards text to the active session's capture.
func (m *Manager) SendText(ctx context.Context, sessionID, text string) error {
	cs, err := m.captureForInput(ctx, sessionID)
	if err != nil {
		return err
	}
	return cs.SendText(ctx, text)
}

// SendScroll forwards a scroll event to the active session's capture.
func (m *Manager) SendScroll(ctx context.Context, sessionID string, xNorm, yNorm, dxNorm, dyNorm float64) error {
	cs, err := m.captureForInput(ctx, sessionID)
	if err != nil {
		return err
	}
	return cs.SendScroll(ctx, xNorm, yNorm, dxNorm, dyNorm)
}
