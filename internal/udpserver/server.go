// Package udpserver implements the Stasis UDP v1 server: handshake, encrypted
// media egress, input/feedback ingress and per-session peer lifecycle.
package udpserver

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"stasis.local/server/internal/capture"
	"stasis.local/server/internal/session"
	"stasis.local/server/internal/store"
	"stasis.local/server/internal/transport"
)

const (
	defaultBind         = "0.0.0.0:40000"
	defaultMaxDatagram  = 1200
	minDatagramBytes    = 1098
	maxDatagramBytes    = 1200
	sessionsCallTimeout = 2 * time.Second
	eventTypeState      = "state"
)

var _ session.MediaSink = (*Server)(nil)

// Config configures the UDP v1 server. Zero values use the defaults:
// Bind "0.0.0.0:40000" and MaxDatagramBytes 1200.
type Config struct {
	Bind             string
	MaxDatagramBytes int
}

// Sessions is the server's dependency on the App Session Manager.
type Sessions interface {
	GetSession(ctx context.Context, id string) (store.Session, error)
	NoteActivity(ctx context.Context, id string) error
	SendTouch(ctx context.Context, sessionID string, action capture.TouchAction, pointerID uint64, xNorm, yNorm, pressure float64) error
	SendKey(ctx context.Context, sessionID string, keycode int32, down bool, repeat uint16) error
	SendText(ctx context.Context, sessionID, text string) error
	SendScroll(ctx context.Context, sessionID string, xNorm, yNorm, dxNorm, dyNorm float64) error
	Subscribe(sessionID string) (<-chan session.Event, func())
}

// Server transports encrypted media to clients and receives input/feedback.
type Server struct {
	cfg      Config
	sessions Sessions

	mu        sync.Mutex
	started   bool
	closed    bool
	conn      net.PacketConn
	ctx       context.Context
	cancel    context.CancelFunc
	peers     map[string]*peer
	closeDone chan struct{}
	closeErr  error

	// Config frames are emitted once at capture start; cache the latest so a
	// peer registered after capture start (first HELLO or resume) still gets
	// SPS/PPS and AudioSpecificConfig before media data. The latest keyframe is
	// replayed too so the new peer can start decoding before the next IDR.
	// Guarded by mu.
	cachedVideoConfig   map[string]capture.VideoFrame
	cachedVideoKeyframe map[string]capture.VideoFrame
	cachedAudioConfig   map[string]capture.AudioFrame

	wg sync.WaitGroup
}

// New validates the configuration and builds a Server. It does not open the socket.
func New(cfg Config, sessions Sessions) (*Server, error) {
	if sessions == nil {
		return nil, errors.New("udpserver: sessions is nil")
	}

	bind := cfg.Bind
	if bind == "" {
		bind = defaultBind
	} else {
		bind = strings.TrimSpace(bind)
		if bind == "" {
			return nil, errors.New("udpserver: bind must not be empty")
		}
	}
	addr, err := net.ResolveUDPAddr("udp", bind)
	if err != nil {
		return nil, fmt.Errorf("udpserver: invalid bind %q: %w", cfg.Bind, err)
	}
	if addr.Port < 1 || addr.Port > 65535 {
		return nil, fmt.Errorf("udpserver: bind port must be between 1 and 65535, got %d", addr.Port)
	}

	maxDatagram := cfg.MaxDatagramBytes
	if maxDatagram == 0 {
		maxDatagram = defaultMaxDatagram
	}
	if maxDatagram < minDatagramBytes || maxDatagram > maxDatagramBytes {
		return nil, fmt.Errorf("udpserver: max datagram bytes must be between %d and %d, got %d", minDatagramBytes, maxDatagramBytes, maxDatagram)
	}

	return &Server{
		cfg:                 Config{Bind: bind, MaxDatagramBytes: maxDatagram},
		sessions:            sessions,
		peers:               make(map[string]*peer),
		cachedVideoConfig:   make(map[string]capture.VideoFrame),
		cachedVideoKeyframe: make(map[string]capture.VideoFrame),
		cachedAudioConfig:   make(map[string]capture.AudioFrame),
	}, nil
}

// Start opens the UDP socket and starts the receive loop. Non-blocking.
func (s *Server) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("udpserver: server is closed")
	}
	if s.started {
		s.mu.Unlock()
		return errors.New("udpserver: server already started")
	}
	s.started = true
	s.mu.Unlock()

	lc := net.ListenConfig{}
	conn, err := lc.ListenPacket(ctx, "udp", s.cfg.Bind)
	if err != nil {
		s.mu.Lock()
		if !s.closed {
			s.started = false
		}
		s.mu.Unlock()
		return fmt.Errorf("udpserver: listen udp %s: %w", s.cfg.Bind, err)
	}

	internalCtx, cancel := context.WithCancel(ctx)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		cancel()
		_ = conn.Close()
		return errors.New("udpserver: server is closed")
	}
	s.conn = conn
	s.ctx = internalCtx
	s.cancel = cancel
	s.wg.Add(1)
	s.mu.Unlock()

	go s.receiveLoop(internalCtx, conn)
	return nil
}

// Close closes the socket, cancels the context, removes peers and waits for
// all goroutines. It is idempotent.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		done := s.closeDone
		s.mu.Unlock()
		if done != nil {
			<-done
		}
		s.mu.Lock()
		err := s.closeErr
		s.mu.Unlock()
		return err
	}
	s.closed = true
	done := make(chan struct{})
	s.closeDone = done
	conn := s.conn
	cancel := s.cancel
	peers := make([]*peer, 0, len(s.peers))
	for _, p := range s.peers {
		peers = append(peers, p)
	}
	s.peers = make(map[string]*peer)
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	var closeErr error
	if conn != nil {
		closeErr = conn.Close()
	}
	for _, p := range peers {
		p.markClosed()
		p.teardown()
	}
	s.wg.Wait()

	s.mu.Lock()
	s.closeErr = closeErr
	close(done)
	s.mu.Unlock()
	return closeErr
}

// LocalAddr returns the local socket address, or nil if it has not started yet.
func (s *Server) LocalAddr() net.Addr {
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	if conn == nil {
		return nil
	}
	return conn.LocalAddr()
}

func (s *Server) isClosed() bool {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	return closed
}

func (s *Server) callContext() (context.Context, context.CancelFunc) {
	s.mu.Lock()
	base := s.ctx
	s.mu.Unlock()
	if base == nil {
		base = context.Background()
	}
	return context.WithTimeout(base, sessionsCallTimeout)
}

func (s *Server) receiveLoop(ctx context.Context, conn net.PacketConn) {
	defer s.wg.Done()

	maxDatagram := s.cfg.MaxDatagramBytes
	buf := make([]byte, maxDatagram+1)
	for {
		n, addr, err := conn.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil || s.isClosed() {
				return
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			slog.Debug("udpserver: receive failed", "err", err)
			return
		}
		if n > maxDatagram {
			continue
		}
		s.handleDatagram(buf[:n], addr, conn)
	}
}

func (s *Server) handleDatagram(dgram []byte, addr net.Addr, conn net.PacketConn) {
	channel, sessionRaw, err := transport.HeaderOf(dgram)
	if err != nil {
		return
	}
	switch channel {
	case transport.ChannelHandshake:
		s.handleHandshake(dgram, sessionRaw, addr, conn)
	case transport.ChannelInput, transport.ChannelFeedback:
		s.handleEncrypted(dgram, channel, sessionRaw, addr, conn)
	default:
		// Video and audio are server→client only.
	}
}

func (s *Server) registerPeer(sessionID string, sessionRaw [16]byte, addr net.Addr, keys transport.Keys) {
	udpAddr := toUDPAddr(addr)
	if udpAddr == nil {
		return
	}
	peerAddr := &net.UDPAddr{
		IP:   append(net.IP(nil), udpAddr.IP...),
		Port: udpAddr.Port,
		Zone: udpAddr.Zone,
	}

	events, unsub := s.sessions.Subscribe(sessionID)
	if unsub == nil {
		unsub = func() {}
	}
	p := newPeer(sessionID, sessionRaw, peerAddr, keys, unsub)

	// Send cached config frames to the new peer before publishing it in the
	// peers map so media frames cannot overtake config on a fresh handshake.
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		p.teardown()
		return
	}
	conn := s.conn
	videoCfg, hasVideoCfg := s.cachedVideoConfig[sessionID]
	videoKeyframe, hasVideoKeyframe := s.cachedVideoKeyframe[sessionID]
	audioCfg, hasAudioCfg := s.cachedAudioConfig[sessionID]
	s.mu.Unlock()
	if conn != nil {
		if hasVideoCfg {
			s.sendVideo(p, conn, videoCfg)
		}
		if hasVideoKeyframe {
			s.sendVideo(p, conn, videoKeyframe)
		}
		if hasAudioCfg {
			s.sendAudio(p, conn, audioCfg)
		}
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		p.teardown()
		return
	}
	old := s.peers[sessionID]
	s.peers[sessionID] = p
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	s.wg.Add(1)
	s.mu.Unlock()

	if old != nil {
		s.removePeer(old)
	}
	go s.watchPeer(ctx, p, events)
}

func (s *Server) removePeer(p *peer) {
	if p == nil {
		return
	}
	p.markClosed()
	s.mu.Lock()
	if s.peers[p.sessionID] == p {
		delete(s.peers, p.sessionID)
	}
	s.mu.Unlock()
	p.teardown()
}

func (s *Server) watchPeer(ctx context.Context, p *peer, events <-chan session.Event) {
	defer s.wg.Done()
	defer p.teardown()

	for {
		select {
		case <-p.stop:
			return
		case <-ctx.Done():
			s.removePeer(p)
			return
		case ev, ok := <-events:
			if !ok {
				s.removePeer(p)
				return
			}
			if ev.Type == eventTypeState && (ev.State == store.SessionStateSuspended || ev.State == store.SessionStateClosed) {
				if ev.State == store.SessionStateClosed {
					s.mu.Lock()
					delete(s.cachedVideoConfig, p.sessionID)
					delete(s.cachedVideoKeyframe, p.sessionID)
					delete(s.cachedAudioConfig, p.sessionID)
					s.mu.Unlock()
				}
				s.removePeer(p)
				return
			}
		}
	}
}

func formatSessionID(id [16]byte) string {
	var out [36]byte
	hex.Encode(out[0:8], id[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], id[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], id[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], id[8:10])
	out[23] = '-'
	hex.Encode(out[24:36], id[10:16])
	return string(out[:])
}

func toUDPAddr(addr net.Addr) *net.UDPAddr {
	if addr == nil {
		return nil
	}
	if ua, ok := addr.(*net.UDPAddr); ok {
		return ua
	}
	ua, err := net.ResolveUDPAddr("udp", addr.String())
	if err != nil {
		return nil
	}
	return ua
}
