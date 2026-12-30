package transport

import (
	"bytes"
	"testing"
)

func TestAudioRoundTrip(t *testing.T) {
	cases := []struct {
		name   string
		pts    int64
		config bool
		data   []byte
	}{
		{name: "config", pts: 0, config: true, data: []byte{0x02, 0x12, 0x10}},
		{name: "frame_small", pts: 123456789, config: false, data: []byte{0x21, 0x10, 0x04, 0x60}},
		{name: "frame_max", pts: 1 << 40, config: false, data: bytes.Repeat([]byte{0xa5}, audioMaxDataSize)},
		{name: "negative_pts", pts: -42, config: true, data: []byte{0xff}},
		{name: "pts_min", pts: -1 << 62, config: false, data: bytes.Repeat([]byte{0x11}, audioMaxDataSize)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := EncodeAudioPayload(tc.pts, tc.config, tc.data)
			if err != nil {
				t.Fatalf("EncodeAudioPayload: %v", err)
			}
			if len(payload) != audioHeaderSize+len(tc.data) {
				t.Fatalf("payload length %d, want %d", len(payload), audioHeaderSize+len(tc.data))
			}
			pts, config, data, err := DecodeAudioPayload(payload)
			if err != nil {
				t.Fatalf("DecodeAudioPayload: %v", err)
			}
			if pts != tc.pts {
				t.Fatalf("pts = %d, want %d", pts, tc.pts)
			}
			if config != tc.config {
				t.Fatalf("config = %v, want %v", config, tc.config)
			}
			if !bytes.Equal(data, tc.data) {
				t.Fatalf("data = % x (len %d), want len %d data", data, len(data), len(tc.data))
			}
		})
	}
}

func TestAudioGoldenPayload(t *testing.T) {
	payload, err := EncodeAudioPayload(123456, true, []byte{0xaa, 0xbb})
	if err != nil {
		t.Fatalf("EncodeAudioPayload: %v", err)
	}
	want := []byte{
		0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0xe2, 0x40, // pts 123456
		0x01,             // flags: config
		0x00, 0x00, 0x00, // reserved
		0xaa, 0xbb, // AAC data
	}
	if !bytes.Equal(payload, want) {
		t.Fatalf("payload = % x, want % x", payload, want)
	}
}

func TestAudioEncodeInvalid(t *testing.T) {
	if _, err := EncodeAudioPayload(0, false, nil); err == nil {
		t.Fatal("empty audio data succeeded")
	}
	if _, err := EncodeAudioPayload(0, false, []byte{}); err == nil {
		t.Fatal("empty audio slice succeeded")
	}
	if _, err := EncodeAudioPayload(0, false, make([]byte, audioMaxDataSize+1)); err == nil {
		t.Fatal("oversized audio data succeeded")
	}
	if _, err := EncodeAudioPayload(0, false, make([]byte, audioMaxDataSize+2)); err == nil {
		t.Fatal("far oversized audio data succeeded")
	}
}

func TestAudioDecodeInvalid(t *testing.T) {
	valid, err := EncodeAudioPayload(7, false, []byte{1, 2, 3})
	if err != nil {
		t.Fatalf("EncodeAudioPayload: %v", err)
	}
	clone := func(src []byte) []byte {
		out := make([]byte, len(src))
		copy(out, src)
		return out
	}

	cases := []struct {
		name string
		fn   func() []byte
	}{
		{name: "empty", fn: func() []byte { return nil }},
		{name: "len1", fn: func() []byte { return make([]byte, 1) }},
		{name: "len11", fn: func() []byte { return make([]byte, 11) }},
		{name: "header_only", fn: func() []byte { return make([]byte, audioHeaderSize) }},
		{name: "header_only_valid_pts", fn: func() []byte {
			b := make([]byte, audioHeaderSize)
			copy(b, valid[:audioHeaderSize])
			return b
		}},
		{name: "reserved9", fn: func() []byte { b := clone(valid); b[9] = 1; return b }},
		{name: "reserved10", fn: func() []byte { b := clone(valid); b[10] = 1; return b }},
		{name: "reserved11", fn: func() []byte { b := clone(valid); b[11] = 0x80; return b }},
		{name: "unknown_flag", fn: func() []byte { b := clone(valid); b[8] |= 0x02; return b }},
		{name: "unknown_flag_high", fn: func() []byte { b := clone(valid); b[8] = 0x80; return b }},
		{name: "oversized", fn: func() []byte {
			b := make([]byte, audioHeaderSize+audioMaxDataSize+1)
			copy(b, valid[:audioHeaderSize])
			return b
		}},
		{name: "max_plus_10", fn: func() []byte {
			b := make([]byte, audioHeaderSize+audioMaxDataSize+10)
			copy(b, valid[:audioHeaderSize])
			return b
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := DecodeAudioPayload(tc.fn()); err == nil {
				t.Fatalf("DecodeAudioPayload(%s) succeeded, want error", tc.name)
			}
		})
	}
}
