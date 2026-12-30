package transport

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	// Feedback message types (channel 4).
	FeedbackNACK           byte = 1
	FeedbackPLI            byte = 2
	FeedbackStats          byte = 3
	FeedbackBitrateRequest byte = 4
	FeedbackInputAck       byte = 5
	FeedbackKeepalive      byte = 6

	feedbackMaxNacks = 256
)

// NackEntry identifies one missing video shard within a frame.
type NackEntry struct {
	GroupID    uint16
	ShardIndex uint16
}

// Feedback is a client-to-server feedback message carried on channel 4.
type Feedback struct {
	Type         byte
	FrameID      uint32
	Nacks        []NackEntry
	RTTUS        uint32
	DecodeUS     uint32
	LossPermille uint16
	FPSX100      uint16
	BitrateKbps  uint32
	InputID      uint32
}

// EncodeFeedback validates and serializes a feedback message:
// type u8 followed by a type-specific body.
func EncodeFeedback(f Feedback) ([]byte, error) {
	switch f.Type {
	case FeedbackNACK:
		if len(f.Nacks) > feedbackMaxNacks {
			return nil, fmt.Errorf("transport: NACK entry count %d exceeds %d", len(f.Nacks), feedbackMaxNacks)
		}
		out := make([]byte, 1+4+2+4*len(f.Nacks))
		out[0] = f.Type
		binary.BigEndian.PutUint32(out[1:5], f.FrameID)
		binary.BigEndian.PutUint16(out[5:7], uint16(len(f.Nacks)))
		off := 7
		for _, n := range f.Nacks {
			binary.BigEndian.PutUint16(out[off:off+2], n.GroupID)
			binary.BigEndian.PutUint16(out[off+2:off+4], n.ShardIndex)
			off += 4
		}
		return out, nil
	case FeedbackPLI:
		out := make([]byte, 5)
		out[0] = f.Type
		binary.BigEndian.PutUint32(out[1:5], f.FrameID)
		return out, nil
	case FeedbackStats:
		out := make([]byte, 1+12)
		out[0] = f.Type
		binary.BigEndian.PutUint32(out[1:5], f.RTTUS)
		binary.BigEndian.PutUint32(out[5:9], f.DecodeUS)
		binary.BigEndian.PutUint16(out[9:11], f.LossPermille)
		binary.BigEndian.PutUint16(out[11:13], f.FPSX100)
		return out, nil
	case FeedbackBitrateRequest:
		out := make([]byte, 5)
		out[0] = f.Type
		binary.BigEndian.PutUint32(out[1:5], f.BitrateKbps)
		return out, nil
	case FeedbackInputAck:
		out := make([]byte, 5)
		out[0] = f.Type
		binary.BigEndian.PutUint32(out[1:5], f.InputID)
		return out, nil
	case FeedbackKeepalive:
		return []byte{f.Type}, nil
	default:
		return nil, fmt.Errorf("transport: invalid feedback type %d", f.Type)
	}
}

// DecodeFeedback parses and validates a channel 4 inner payload. Exact lengths
// and NACK counts are enforced; trailing bytes are rejected.
func DecodeFeedback(payload []byte) (Feedback, error) {
	var f Feedback
	if len(payload) < 1 {
		return f, errors.New("transport: feedback payload is empty")
	}
	f.Type = payload[0]
	body := payload[1:]

	switch f.Type {
	case FeedbackNACK:
		if len(body) < 6 {
			return f, fmt.Errorf("transport: NACK body length %d too short", len(body))
		}
		f.FrameID = binary.BigEndian.Uint32(body[0:4])
		count := int(binary.BigEndian.Uint16(body[4:6]))
		if count > feedbackMaxNacks {
			return f, fmt.Errorf("transport: NACK entry count %d exceeds %d", count, feedbackMaxNacks)
		}
		want := 6 + 4*count
		if len(body) != want {
			return f, fmt.Errorf("transport: NACK body length %d, want %d for %d entries", len(body), want, count)
		}
		f.Nacks = make([]NackEntry, count)
		off := 6
		for i := range count {
			f.Nacks[i] = NackEntry{
				GroupID:    binary.BigEndian.Uint16(body[off : off+2]),
				ShardIndex: binary.BigEndian.Uint16(body[off+2 : off+4]),
			}
			off += 4
		}
	case FeedbackPLI:
		if len(body) != 4 {
			return f, fmt.Errorf("transport: PLI body length %d, want 4", len(body))
		}
		f.FrameID = binary.BigEndian.Uint32(body[0:4])
	case FeedbackStats:
		if len(body) != 12 {
			return f, fmt.Errorf("transport: STATS body length %d, want 12", len(body))
		}
		f.RTTUS = binary.BigEndian.Uint32(body[0:4])
		f.DecodeUS = binary.BigEndian.Uint32(body[4:8])
		f.LossPermille = binary.BigEndian.Uint16(body[8:10])
		f.FPSX100 = binary.BigEndian.Uint16(body[10:12])
	case FeedbackBitrateRequest:
		if len(body) != 4 {
			return f, fmt.Errorf("transport: BITRATE_REQUEST body length %d, want 4", len(body))
		}
		f.BitrateKbps = binary.BigEndian.Uint32(body[0:4])
	case FeedbackInputAck:
		if len(body) != 4 {
			return f, fmt.Errorf("transport: INPUT_ACK body length %d, want 4", len(body))
		}
		f.InputID = binary.BigEndian.Uint32(body[0:4])
	case FeedbackKeepalive:
		if len(body) != 0 {
			return f, fmt.Errorf("transport: KEEPALIVE body length %d, want 0", len(body))
		}
	default:
		return f, fmt.Errorf("transport: invalid feedback type %d", f.Type)
	}
	return f, nil
}
