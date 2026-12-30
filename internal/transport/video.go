package transport

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	// VideoShardSize is the fixed byte length of every video shard payload.
	VideoShardSize = 1024

	videoHeaderSize      = 28
	videoPayloadSize     = videoHeaderSize + VideoShardSize // 1052
	videoMaxGroupData    = 64
	videoMaxGroupParity  = 16
	videoFlagKeyframe    = 1 << 0
	videoFlagConfig      = 1 << 1
	videoFlagParity      = 1 << 2
	videoDefinedFlagMask = videoFlagKeyframe | videoFlagConfig | videoFlagParity
)

// VideoShard is one FEC-protected fragment of a video access unit, as carried
// inside the channel 1 inner payload.
type VideoShard struct {
	FrameID           uint32
	PTSMicros         int64
	Keyframe          bool
	Config            bool
	Parity            bool
	GroupID           uint16
	ShardIndex        uint16
	GroupDataShards   uint16
	GroupParityShards uint16
	FrameSize         uint32
	Data              []byte // always exactly VideoShardSize bytes after encode/decode/build
}

// BuildVideoShards fragments a video access unit into fixed-size data shards,
// splits them into groups of at most 64 data shards, and adds Reed-Solomon
// parity shards per group. Within each group the data shards are returned
// before the parity shards; groups are emitted in order starting at group 0.
func BuildVideoShards(frameID uint32, ptsMicros int64, keyframe, config bool, data []byte, fecRatio float64) ([]VideoShard, error) {
	if len(data) == 0 {
		return nil, errors.New("transport: video frame data is empty")
	}
	if len(data) > math.MaxUint32 {
		return nil, fmt.Errorf("transport: video frame too large: %d bytes", len(data))
	}
	if math.IsNaN(fecRatio) || fecRatio < 0 || fecRatio > 1 {
		return nil, fmt.Errorf("transport: invalid video FEC ratio %v", fecRatio)
	}

	frameSize := uint32(len(data))
	numData := (len(data) + VideoShardSize - 1) / VideoShardSize
	shards := make([]VideoShard, 0, numData+numData/4)

	groupID := 0
	for start := 0; start < numData; start += videoMaxGroupData {
		end := start + videoMaxGroupData
		if end > numData {
			end = numData
		}
		k := end - start
		r := 0
		if fecRatio > 0 {
			r = int(math.Ceil(float64(k) * fecRatio))
			if r > k {
				r = k
			}
			if r > videoMaxGroupParity {
				r = videoMaxGroupParity
			}
		}

		groupData := make([][]byte, k)
		for i := range k {
			shardIdx := start + i
			buf := make([]byte, VideoShardSize)
			offset := shardIdx * VideoShardSize
			if offset < len(data) {
				copy(buf, data[offset:])
			}
			groupData[i] = buf
		}

		parity, err := RSEncode(groupData, r)
		if err != nil {
			return nil, err
		}

		base := VideoShard{
			FrameID:           frameID,
			PTSMicros:         ptsMicros,
			Keyframe:          keyframe,
			Config:            config,
			GroupID:           uint16(groupID),
			GroupDataShards:   uint16(k),
			GroupParityShards: uint16(r),
			FrameSize:         frameSize,
		}
		for i := range k {
			sh := base
			sh.ShardIndex = uint16(i)
			sh.Data = groupData[i]
			shards = append(shards, sh)
		}
		for i := range r {
			sh := base
			sh.Parity = true
			sh.ShardIndex = uint16(k + i)
			sh.Data = parity[i]
			shards = append(shards, sh)
		}
		groupID++
	}
	return shards, nil
}

func validateVideoShard(sh VideoShard) error {
	if len(sh.Data) != VideoShardSize {
		return fmt.Errorf("transport: video shard data length %d, want %d", len(sh.Data), VideoShardSize)
	}
	if sh.FrameSize == 0 {
		return errors.New("transport: video shard frame size must be positive")
	}
	if sh.GroupDataShards == 0 || sh.GroupDataShards > videoMaxGroupData {
		return fmt.Errorf("transport: invalid video group data shard count %d", sh.GroupDataShards)
	}
	if sh.GroupParityShards > videoMaxGroupParity {
		return fmt.Errorf("transport: invalid video group parity shard count %d", sh.GroupParityShards)
	}
	total := sh.GroupDataShards + sh.GroupParityShards
	if sh.ShardIndex >= total {
		return fmt.Errorf("transport: video shard index %d out of range [0,%d)", sh.ShardIndex, total)
	}
	if sh.Parity != (sh.ShardIndex >= sh.GroupDataShards) {
		return fmt.Errorf("transport: video shard parity flag inconsistent with index %d (k=%d)", sh.ShardIndex, sh.GroupDataShards)
	}
	return nil
}

// EncodeVideoShard validates and serializes a shard into the 1052-byte channel
// 1 inner payload.
func EncodeVideoShard(sh VideoShard) ([]byte, error) {
	if err := validateVideoShard(sh); err != nil {
		return nil, err
	}
	out := make([]byte, videoPayloadSize)
	binary.BigEndian.PutUint32(out[0:4], sh.FrameID)
	binary.BigEndian.PutUint64(out[4:12], uint64(sh.PTSMicros))
	flags := byte(0)
	if sh.Keyframe {
		flags |= videoFlagKeyframe
	}
	if sh.Config {
		flags |= videoFlagConfig
	}
	if sh.Parity {
		flags |= videoFlagParity
	}
	out[12] = flags
	// out[13] reserved = 0
	binary.BigEndian.PutUint16(out[14:16], sh.GroupID)
	binary.BigEndian.PutUint16(out[16:18], sh.ShardIndex)
	binary.BigEndian.PutUint16(out[18:20], sh.GroupDataShards)
	binary.BigEndian.PutUint16(out[20:22], sh.GroupParityShards)
	binary.BigEndian.PutUint32(out[22:26], sh.FrameSize)
	// out[26:28] reserved = 0
	copy(out[videoHeaderSize:], sh.Data)
	return out, nil
}

// DecodeVideoShard parses and validates a 1052-byte channel 1 inner payload.
func DecodeVideoShard(payload []byte) (VideoShard, error) {
	if len(payload) != videoPayloadSize {
		return VideoShard{}, fmt.Errorf("transport: video payload length %d, want %d", len(payload), videoPayloadSize)
	}
	if payload[13] != 0 || payload[26] != 0 || payload[27] != 0 {
		return VideoShard{}, errors.New("transport: video header reserved bytes must be zero")
	}
	flags := payload[12]
	if flags&^byte(videoDefinedFlagMask) != 0 {
		return VideoShard{}, fmt.Errorf("transport: unknown video frame flag bits 0x%02x", flags)
	}
	sh := VideoShard{
		FrameID:           binary.BigEndian.Uint32(payload[0:4]),
		PTSMicros:         int64(binary.BigEndian.Uint64(payload[4:12])),
		Keyframe:          flags&videoFlagKeyframe != 0,
		Config:            flags&videoFlagConfig != 0,
		Parity:            flags&videoFlagParity != 0,
		GroupID:           binary.BigEndian.Uint16(payload[14:16]),
		ShardIndex:        binary.BigEndian.Uint16(payload[16:18]),
		GroupDataShards:   binary.BigEndian.Uint16(payload[18:20]),
		GroupParityShards: binary.BigEndian.Uint16(payload[20:22]),
		FrameSize:         binary.BigEndian.Uint32(payload[22:26]),
		Data:              make([]byte, VideoShardSize),
	}
	copy(sh.Data, payload[videoHeaderSize:])
	if err := validateVideoShard(sh); err != nil {
		return VideoShard{}, err
	}
	return sh, nil
}
