package udpserver

import (
	"log/slog"
	"net"

	"stasis.local/server/internal/capture"
	"stasis.local/server/internal/transport"
)

const (
	maxCachedFrames = 30
	maxCachedBytes  = 8 << 20
)

type encodedShard struct {
	groupID    uint16
	shardIndex uint16
	payload    []byte
}

type cachedFrame struct {
	frameID  uint32
	keyframe bool
	bytes    int
	shards   []encodedShard
}

type frameCache struct {
	order []*cachedFrame
	byID  map[uint32]*cachedFrame
	bytes int
}

func newFrameCache() *frameCache {
	return &frameCache{byID: make(map[uint32]*cachedFrame)}
}

func (c *frameCache) add(fr *cachedFrame) {
	if fr == nil {
		return
	}
	if old, ok := c.byID[fr.frameID]; ok {
		for i, f := range c.order {
			if f == old {
				c.order = append(c.order[:i], c.order[i+1:]...)
				break
			}
		}
		delete(c.byID, fr.frameID)
		c.bytes -= old.bytes
	}

	c.order = append(c.order, fr)
	c.byID[fr.frameID] = fr
	c.bytes += fr.bytes

	for len(c.order) > 0 && (len(c.order) > maxCachedFrames || c.bytes > maxCachedBytes) {
		oldest := c.order[0]
		c.order[0] = nil
		c.order = c.order[1:]
		if len(c.order) == 0 {
			c.order = nil
		}
		delete(c.byID, oldest.frameID)
		c.bytes -= oldest.bytes
	}
}

func (c *frameCache) get(frameID uint32) *cachedFrame {
	if c == nil {
		return nil
	}
	return c.byID[frameID]
}

func (c *frameCache) latestKeyframe() *cachedFrame {
	if c == nil {
		return nil
	}
	for i := len(c.order) - 1; i >= 0; i-- {
		if c.order[i].keyframe {
			return c.order[i]
		}
	}
	return nil
}

// HandleVideo packetizes a video frame, caches it for NACK/PLI and sends it.
func (s *Server) HandleVideo(sessionID string, frame capture.VideoFrame) {
	s.mu.Lock()
	p := s.peers[sessionID]
	conn := s.conn
	if frame.Config {
		s.cachedVideoConfig[sessionID] = frame
	}
	if frame.Keyframe {
		s.cachedVideoKeyframe[sessionID] = frame
	}
	s.mu.Unlock()
	if p == nil || conn == nil {
		return
	}
	s.sendVideo(p, conn, frame)
}

// sendVideo packetizes and sends a frame to a specific peer.
func (s *Server) sendVideo(p *peer, conn net.PacketConn, frame capture.VideoFrame) {
	if p == nil || conn == nil {
		return
	}
	sessionID := p.sessionID
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}

	p.frameID++
	frameID := p.frameID
	ratio := p.fecRatio

	shards, err := transport.BuildVideoShards(frameID, frame.PTSMicros, frame.Keyframe, frame.Config, frame.Data, ratio)
	if err != nil {
		slog.Debug("udpserver: build video shards failed", "err", err, "session", sessionID)
		return
	}

	encoded := make([]encodedShard, 0, len(shards))
	totalBytes := 0
	for _, sh := range shards {
		payload, err := transport.EncodeVideoShard(sh)
		if err != nil {
			slog.Warn("udpserver: encode video shard failed", "err", err, "session", sessionID)
			return
		}
		encoded = append(encoded, encodedShard{
			groupID:    sh.GroupID,
			shardIndex: sh.ShardIndex,
			payload:    payload,
		})
		totalBytes += len(payload)
	}

	p.cache.add(&cachedFrame{
		frameID:  frameID,
		keyframe: frame.Keyframe,
		bytes:    totalBytes,
		shards:   encoded,
	})

	for _, es := range encoded {
		s.sendVideoLocked(p, conn, es.payload)
	}
}

// HandleAudio sends a single audio frame per datagram.
func (s *Server) HandleAudio(sessionID string, frame capture.AudioFrame) {
	s.mu.Lock()
	p := s.peers[sessionID]
	conn := s.conn
	if frame.Config {
		s.cachedAudioConfig[sessionID] = frame
	}
	s.mu.Unlock()
	if p == nil || conn == nil {
		return
	}
	s.sendAudio(p, conn, frame)
}

// sendAudio sends a single audio frame to a specific peer.
func (s *Server) sendAudio(p *peer, conn net.PacketConn, frame capture.AudioFrame) {
	if p == nil || conn == nil {
		return
	}
	sessionID := p.sessionID
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}

	payload, err := transport.EncodeAudioPayload(frame.PTSMicros, frame.Config, frame.Data)
	if err != nil {
		slog.Debug("udpserver: encode audio payload failed", "err", err, "session", sessionID)
		return
	}
	p.audioSeq++
	wire, err := transport.EncodePacket(transport.Packet{
		Channel:   transport.ChannelAudio,
		SessionID: p.sessionRaw,
		Seq:       p.audioSeq,
		Payload:   payload,
	}, p.keys.S2CAudio)
	if err != nil {
		slog.Warn("udpserver: encode audio packet failed", "err", err, "session", sessionID)
		return
	}
	if _, err := conn.WriteTo(wire, p.addr); err != nil {
		slog.Debug("udpserver: write audio packet failed", "err", err, "session", sessionID)
	}
}

// sendVideoLocked requires p.mu to be held.
func (s *Server) sendVideoLocked(p *peer, conn net.PacketConn, payload []byte) {
	p.videoSeq++
	wire, err := transport.EncodePacket(transport.Packet{
		Channel:   transport.ChannelVideo,
		SessionID: p.sessionRaw,
		Seq:       p.videoSeq,
		Payload:   payload,
	}, p.keys.S2CVideo)
	if err != nil {
		slog.Warn("udpserver: encode video packet failed", "err", err, "session", p.sessionID)
		return
	}
	if _, err := conn.WriteTo(wire, p.addr); err != nil {
		slog.Debug("udpserver: write video packet failed", "err", err, "session", p.sessionID)
	}
}
