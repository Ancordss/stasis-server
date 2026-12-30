package udpserver

import (
	"net"
	"sync"

	"stasis.local/server/internal/transport"
)

type peer struct {
	sessionID  string
	sessionRaw [16]byte
	addr       *net.UDPAddr
	keys       transport.Keys
	replayIn   *transport.ReplayWindow
	replayFb   *transport.ReplayWindow

	mu          sync.Mutex
	closed      bool
	videoSeq    uint64
	audioSeq    uint64
	feedbackSeq uint64
	frameID     uint32
	fecRatio    float64
	cache       *frameCache

	// Accessed only by the receive loop.
	lastMove map[byte]uint32
	applied  inputDedup

	stop         chan struct{}
	unsub        func()
	teardownOnce sync.Once
}

func newPeer(sessionID string, sessionRaw [16]byte, addr *net.UDPAddr, keys transport.Keys, unsub func()) *peer {
	return &peer{
		sessionID:  sessionID,
		sessionRaw: sessionRaw,
		addr:       addr,
		keys:       keys,
		replayIn:   transport.NewReplayWindow(),
		replayFb:   transport.NewReplayWindow(),
		cache:      newFrameCache(),
		lastMove:   make(map[byte]uint32),
		stop:       make(chan struct{}),
		unsub:      unsub,
	}
}

func (p *peer) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

func (p *peer) markClosed() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
}

func (p *peer) teardown() {
	p.teardownOnce.Do(func() {
		if p.unsub != nil {
			p.unsub()
		}
		close(p.stop)
	})
}
