package transport

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	audioHeaderSize = 12
	// audioMaxDataSize is the largest AAC access unit that fits in a single
	// datagram: 1154 bytes of plaintext minus the 12-byte inner header.
	audioMaxDataSize = 1142
	audioFlagConfig  = 1 << 0
)

// EncodeAudioPayload serializes one audio access unit into the channel 2 inner
// payload: 12-byte header plus non-empty AAC data of at most 1142 bytes.
func EncodeAudioPayload(ptsMicros int64, config bool, data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("transport: audio data is empty")
	}
	if len(data) > audioMaxDataSize {
		return nil, fmt.Errorf("transport: audio data length %d exceeds %d", len(data), audioMaxDataSize)
	}
	out := make([]byte, audioHeaderSize+len(data))
	binary.BigEndian.PutUint64(out[0:8], uint64(ptsMicros))
	if config {
		out[8] = audioFlagConfig
	}
	// out[9:12] reserved = 0
	copy(out[audioHeaderSize:], data)
	return out, nil
}

// DecodeAudioPayload parses and validates a channel 2 inner payload.
func DecodeAudioPayload(payload []byte) (ptsMicros int64, config bool, data []byte, err error) {
	if len(payload) < audioHeaderSize+1 {
		return 0, false, nil, fmt.Errorf("transport: audio payload length %d too short", len(payload))
	}
	dataLen := len(payload) - audioHeaderSize
	if dataLen > audioMaxDataSize {
		return 0, false, nil, fmt.Errorf("transport: audio data length %d exceeds %d", dataLen, audioMaxDataSize)
	}
	flags := payload[8]
	if flags&^byte(audioFlagConfig) != 0 {
		return 0, false, nil, fmt.Errorf("transport: unknown audio flag bits 0x%02x", flags)
	}
	if payload[9] != 0 || payload[10] != 0 || payload[11] != 0 {
		return 0, false, nil, errors.New("transport: audio header reserved bytes must be zero")
	}
	ptsMicros = int64(binary.BigEndian.Uint64(payload[0:8]))
	config = flags&audioFlagConfig != 0
	data = make([]byte, dataLen)
	copy(data, payload[audioHeaderSize:])
	return ptsMicros, config, data, nil
}
