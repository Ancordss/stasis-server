package udpserver

import (
	"log/slog"
	"net"

	"stasis.local/server/internal/transport"
)

const (
	fecMinRatio = 0.05
	fecMaxRatio = 0.30
	fecDecay    = 0.02
)

func (s *Server) handleFeedback(p *peer, conn net.PacketConn, payload []byte) {
	fb, err := transport.DecodeFeedback(payload)
	if err != nil {
		return
	}

	switch fb.Type {
	case transport.FeedbackNACK:
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.closed {
			return
		}
		for _, n := range fb.Nacks {
			fr := p.cache.get(fb.FrameID)
			if fr == nil {
				continue
			}
			for _, es := range fr.shards {
				if es.groupID == n.GroupID && es.shardIndex == n.ShardIndex {
					s.sendVideoLocked(p, conn, es.payload)
					break
				}
			}
		}
	case transport.FeedbackPLI:
		// Re-send the last captured keyframe with a new frameID. The client's
		// assembler discards already-delivered frameIDs (nextDeliveryID), so
		// resending old shards does not recover a stuck decoder. Also the peer
		// frame cache (30 frames) may have evicted it; the persistent keyframe
		// lives in cachedVideoKeyframe.
		s.mu.Lock()
		keyframe, ok := s.cachedVideoKeyframe[p.sessionID]
		s.mu.Unlock()
		if !ok {
			slog.Debug("udpserver: PLI without keyframe", "session_id", p.sessionID)
			return
		}
		slog.Debug("udpserver: PLI resend keyframe", "session_id", p.sessionID, "bytes", len(keyframe.Data))
		s.sendVideo(p, conn, keyframe)
	case transport.FeedbackStats:
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.closed {
			return
		}
		slog.Debug("udpserver: client stats",
			"session_id", p.sessionID,
			"rtt_us", fb.RTTUS,
			"decode_us", fb.DecodeUS,
			"loss_permille", fb.LossPermille,
			"fps_x100", fb.FPSX100,
			"fec_ratio_before", p.fecRatio,
		)
		if fb.LossPermille == 0 {
			p.fecRatio -= fecDecay
			if p.fecRatio < 0 {
				p.fecRatio = 0
			}
		} else {
			ratio := 2 * float64(fb.LossPermille) / 1000
			if ratio < fecMinRatio {
				ratio = fecMinRatio
			}
			if ratio > fecMaxRatio {
				ratio = fecMaxRatio
			}
			p.fecRatio = ratio
		}
	case transport.FeedbackBitrateRequest, transport.FeedbackInputAck, transport.FeedbackKeepalive:
		// No effect in Phase 1; activity was already recorded when the packet was received.
	default:
	}
}
