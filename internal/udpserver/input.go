package udpserver

import (
	"context"
	"log/slog"
	"net"

	"stasis.local/server/internal/capture"
	"stasis.local/server/internal/transport"
)

const (
	inputDedupLimit = 2048
	maxPointerID    = 9
	maxKeycodeValue = 1<<31 - 1
	normUint16Max   = 65535.0
	normScrollMax   = 32767.0
)

type inputDedup struct {
	set  map[uint32]struct{}
	ring [inputDedupLimit]uint32
	pos  int
	used int
}

func (d *inputDedup) has(id uint32) bool {
	_, ok := d.set[id]
	return ok
}

func (d *inputDedup) add(id uint32) {
	if d.set == nil {
		d.set = make(map[uint32]struct{})
	}
	if _, ok := d.set[id]; ok {
		return
	}
	if d.used == inputDedupLimit {
		old := d.ring[d.pos]
		delete(d.set, old)
	} else {
		d.used++
	}
	d.ring[d.pos] = id
	d.pos = (d.pos + 1) % inputDedupLimit
	d.set[id] = struct{}{}
}

func normUint16(v uint16) float64 {
	return float64(v) / normUint16Max
}

func (s *Server) handleEncrypted(dgram []byte, channel byte, sessionRaw [16]byte, addr net.Addr, conn net.PacketConn) {
	sessionID := formatSessionID(sessionRaw)

	s.mu.Lock()
	p := s.peers[sessionID]
	s.mu.Unlock()
	if p == nil || conn == nil {
		return
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	keys := p.keys
	peerAddr := p.addr
	p.mu.Unlock()

	inAddr := toUDPAddr(addr)
	if inAddr == nil || peerAddr == nil || inAddr.Port != peerAddr.Port || !inAddr.IP.Equal(peerAddr.IP) {
		return
	}

	var (
		key    []byte
		window *transport.ReplayWindow
	)
	switch channel {
	case transport.ChannelInput:
		key = keys.C2SInput
		window = p.replayIn
	case transport.ChannelFeedback:
		key = keys.C2SFeedback
		window = p.replayFb
	default:
		return
	}

	pkt, err := transport.DecodePacket(dgram, key)
	if err != nil {
		return
	}
	if !window.Allow(pkt.Seq) {
		return
	}

	ctx, cancel := s.callContext()
	defer cancel()
	_ = s.sessions.NoteActivity(ctx, sessionID)

	if p.isClosed() {
		return
	}

	switch channel {
	case transport.ChannelInput:
		s.handleInput(ctx, p, conn, pkt.Payload)
	case transport.ChannelFeedback:
		s.handleFeedback(p, conn, pkt.Payload)
	}
}

func (s *Server) handleInput(ctx context.Context, p *peer, conn net.PacketConn, payload []byte) {
	in, err := transport.DecodeInput(payload)
	if err != nil {
		return
	}

	switch in.Type {
	case transport.InputClipboard:
		return
	case transport.InputTouchMove:
		if in.PointerID > maxPointerID {
			return
		}
		if in.InputID <= p.lastMove[in.PointerID] {
			return
		}
		err := s.sessions.SendTouch(ctx, p.sessionID, capture.TouchMove,
			uint64(in.PointerID), normUint16(in.XNorm), normUint16(in.YNorm), normUint16(in.Pressure))
		if err != nil {
			return
		}
		p.lastMove[in.PointerID] = in.InputID
		return
	case transport.InputTouchDown, transport.InputTouchUp, transport.InputTouchCancel:
		if in.PointerID > maxPointerID {
			return
		}
	case transport.InputKey, transport.InputText, transport.InputScroll:
	default:
		return
	}

	if p.applied.has(in.InputID) {
		s.sendInputAck(p, conn, in.InputID)
		return
	}

	var callErr error
	switch in.Type {
	case transport.InputTouchDown:
		callErr = s.sessions.SendTouch(ctx, p.sessionID, capture.TouchDown,
			uint64(in.PointerID), normUint16(in.XNorm), normUint16(in.YNorm), normUint16(in.Pressure))
	case transport.InputTouchUp:
		callErr = s.sessions.SendTouch(ctx, p.sessionID, capture.TouchUp,
			uint64(in.PointerID), normUint16(in.XNorm), normUint16(in.YNorm), normUint16(in.Pressure))
	case transport.InputTouchCancel:
		callErr = s.sessions.SendTouch(ctx, p.sessionID, capture.TouchCancel,
			uint64(in.PointerID), normUint16(in.XNorm), normUint16(in.YNorm), normUint16(in.Pressure))
	case transport.InputKey:
		if in.Keycode > maxKeycodeValue {
			return
		}
		callErr = s.sessions.SendKey(ctx, p.sessionID, int32(in.Keycode), in.KeyDown, in.Repeat)
	case transport.InputText:
		callErr = s.sessions.SendText(ctx, p.sessionID, in.Text)
	case transport.InputScroll:
		callErr = s.sessions.SendScroll(ctx, p.sessionID,
			normUint16(in.XNorm), normUint16(in.YNorm),
			float64(in.ScrollDX)/normScrollMax, float64(in.ScrollDY)/normScrollMax)
	default:
		return
	}
	if callErr != nil {
		return
	}

	p.applied.add(in.InputID)
	s.sendInputAck(p, conn, in.InputID)
}

func (s *Server) sendInputAck(p *peer, conn net.PacketConn, inputID uint32) {
	payload, err := transport.EncodeFeedback(transport.Feedback{
		Type:    transport.FeedbackInputAck,
		InputID: inputID,
	})
	if err != nil {
		slog.Warn("udpserver: encode input ack failed", "err", err, "session", p.sessionID)
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || conn == nil {
		return
	}
	p.feedbackSeq++
	wire, err := transport.EncodePacket(transport.Packet{
		Channel:   transport.ChannelFeedback,
		SessionID: p.sessionRaw,
		Seq:       p.feedbackSeq,
		Payload:   payload,
	}, p.keys.S2CFeedback)
	if err != nil {
		slog.Warn("udpserver: encode input ack packet failed", "err", err, "session", p.sessionID)
		return
	}
	if _, err := conn.WriteTo(wire, p.addr); err != nil {
		slog.Debug("udpserver: write input ack failed", "err", err, "session", p.sessionID)
	}
}
