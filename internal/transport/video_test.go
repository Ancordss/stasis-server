package transport

import (
	"bytes"
	"math"
	"math/rand/v2"
	"reflect"
	"testing"
)

func videoTestShardsEqual(a, b VideoShard) bool {
	if a.FrameID != b.FrameID || a.PTSMicros != b.PTSMicros ||
		a.Keyframe != b.Keyframe || a.Config != b.Config || a.Parity != b.Parity ||
		a.GroupID != b.GroupID || a.ShardIndex != b.ShardIndex ||
		a.GroupDataShards != b.GroupDataShards || a.GroupParityShards != b.GroupParityShards ||
		a.FrameSize != b.FrameSize {
		return false
	}
	return bytes.Equal(a.Data, b.Data)
}

func TestBuildVideoShardsSmallAndGoldenHeader(t *testing.T) {
	const frameID = 42
	const pts = 123456
	data := []byte("hello")

	shards, err := BuildVideoShards(frameID, pts, true, false, data, 0)
	if err != nil {
		t.Fatalf("BuildVideoShards: %v", err)
	}
	if len(shards) != 1 {
		t.Fatalf("got %d shards, want 1", len(shards))
	}
	sh := shards[0]
	if sh.FrameID != frameID || sh.PTSMicros != pts {
		t.Fatalf("frame ID/PTS mismatch: %+v", sh)
	}
	if !sh.Keyframe || sh.Config || sh.Parity {
		t.Fatalf("flags mismatch: keyframe=%v config=%v parity=%v", sh.Keyframe, sh.Config, sh.Parity)
	}
	if sh.GroupID != 0 || sh.ShardIndex != 0 || sh.GroupDataShards != 1 || sh.GroupParityShards != 0 {
		t.Fatalf("group fields mismatch: %+v", sh)
	}
	if sh.FrameSize != 5 {
		t.Fatalf("frame size %d, want 5", sh.FrameSize)
	}
	if len(sh.Data) != VideoShardSize {
		t.Fatalf("data length %d, want %d", len(sh.Data), VideoShardSize)
	}
	if !bytes.Equal(sh.Data[:5], data) {
		t.Fatalf("data prefix = %q, want %q", sh.Data[:5], data)
	}
	for i := 5; i < VideoShardSize; i++ {
		if sh.Data[i] != 0 {
			t.Fatalf("data padding at %d = 0x%02x, want 0", i, sh.Data[i])
		}
	}

	raw, err := EncodeVideoShard(sh)
	if err != nil {
		t.Fatalf("EncodeVideoShard: %v", err)
	}
	if len(raw) != 1052 {
		t.Fatalf("encoded length %d, want 1052", len(raw))
	}
	wantHeader := []byte{
		0x00, 0x00, 0x00, 0x2a, // frame_id 42
		0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0xe2, 0x40, // pts 123456
		0x01,       // flags: keyframe
		0x00,       // reserved
		0x00, 0x00, // group_id
		0x00, 0x00, // shard_index
		0x00, 0x01, // group_data_shards
		0x00, 0x00, // group_parity_shards
		0x00, 0x00, 0x00, 0x05, // frame_size
		0x00, 0x00, // reserved
	}
	if !bytes.Equal(raw[:28], wantHeader) {
		t.Fatalf("header = % x, want % x", raw[:28], wantHeader)
	}
	if !bytes.Equal(raw[28:], sh.Data) {
		t.Fatal("encoded shard data mismatch")
	}

	dec, err := DecodeVideoShard(raw)
	if err != nil {
		t.Fatalf("DecodeVideoShard: %v", err)
	}
	if !videoTestShardsEqual(dec, sh) {
		t.Fatalf("roundtrip mismatch:\n got %+v\nwant %+v", dec, sh)
	}
}

func TestBuildVideoShardsParityCounts(t *testing.T) {
	cases := []struct {
		k     int
		ratio float64
		wantR int
	}{
		{k: 1, ratio: 0, wantR: 0},
		{k: 1, ratio: 0.2, wantR: 1},
		{k: 2, ratio: 0.2, wantR: 1},
		{k: 5, ratio: 0.25, wantR: 2},
		{k: 10, ratio: 0.01, wantR: 1},
		{k: 10, ratio: 0.5, wantR: 5},
		{k: 10, ratio: 1, wantR: 10},
		{k: 30, ratio: 0.05, wantR: 2},
		{k: 30, ratio: 0.2, wantR: 6},
		{k: 64, ratio: 0.2, wantR: 13},
		{k: 64, ratio: 1, wantR: 16},
	}
	for _, tc := range cases {
		data := make([]byte, tc.k*VideoShardSize)
		for i := range data {
			data[i] = byte(i)
		}
		shards, err := BuildVideoShards(1, 2, true, true, data, tc.ratio)
		if err != nil {
			t.Fatalf("k=%d ratio=%v: BuildVideoShards: %v", tc.k, tc.ratio, err)
		}
		wantTotal := tc.k + tc.wantR
		if len(shards) != wantTotal {
			t.Fatalf("k=%d ratio=%v: got %d shards, want %d", tc.k, tc.ratio, len(shards), wantTotal)
		}
		for i, sh := range shards {
			if sh.GroupID != 0 {
				t.Fatalf("k=%d ratio=%v: shard %d group ID %d, want 0", tc.k, tc.ratio, i, sh.GroupID)
			}
			if sh.ShardIndex != uint16(i) {
				t.Fatalf("k=%d ratio=%v: shard %d index %d, want %d", tc.k, tc.ratio, i, sh.ShardIndex, i)
			}
			if int(sh.GroupDataShards) != tc.k {
				t.Fatalf("k=%d ratio=%v: shard %d data shards %d", tc.k, tc.ratio, i, sh.GroupDataShards)
			}
			if int(sh.GroupParityShards) != tc.wantR {
				t.Fatalf("k=%d ratio=%v: shard %d parity shards %d, want %d", tc.k, tc.ratio, i, sh.GroupParityShards, tc.wantR)
			}
			if len(sh.Data) != VideoShardSize {
				t.Fatalf("k=%d ratio=%v: shard %d data length %d", tc.k, tc.ratio, i, len(sh.Data))
			}
			wantParity := i >= tc.k
			if sh.Parity != wantParity {
				t.Fatalf("k=%d ratio=%v: shard %d parity=%v, want %v", tc.k, tc.ratio, i, sh.Parity, wantParity)
			}
			if !sh.Keyframe || !sh.Config {
				t.Fatalf("k=%d ratio=%v: shard %d flags lost", tc.k, tc.ratio, i)
			}
			if sh.FrameSize != uint32(len(data)) {
				t.Fatalf("k=%d ratio=%v: shard %d frame size %d", tc.k, tc.ratio, i, sh.FrameSize)
			}
		}
	}
}

func videoTestRecoverGroup(t *testing.T, shards []VideoShard, drop map[uint16]bool) []byte {
	t.Helper()
	k := int(shards[0].GroupDataShards)
	r := int(shards[0].GroupParityShards)
	avail := make(map[int][]byte)
	for _, sh := range shards {
		if drop[sh.ShardIndex] {
			continue
		}
		raw, err := EncodeVideoShard(sh)
		if err != nil {
			t.Fatalf("EncodeVideoShard(group %d shard %d): %v", sh.GroupID, sh.ShardIndex, err)
		}
		dec, err := DecodeVideoShard(raw)
		if err != nil {
			t.Fatalf("DecodeVideoShard(group %d shard %d): %v", sh.GroupID, sh.ShardIndex, err)
		}
		if !videoTestShardsEqual(dec, sh) {
			t.Fatalf("wire roundtrip mismatch for group %d shard %d", sh.GroupID, sh.ShardIndex)
		}
		avail[int(dec.ShardIndex)] = dec.Data
	}
	rec, err := RSDecode(avail, k, r, VideoShardSize)
	if err != nil {
		t.Fatalf("RSDecode(group %d, k=%d, r=%d, avail=%d): %v", shards[0].GroupID, k, r, len(avail), err)
	}
	out := make([]byte, 0, k*VideoShardSize)
	for _, d := range rec {
		out = append(out, d...)
	}
	return out
}

func TestVideoMultiGroupReassembly(t *testing.T) {
	data := make([]byte, 65*VideoShardSize+100)
	rng := rand.New(rand.NewPCG(99, 0x9e3779b97f4a7c15))
	for i := range data {
		data[i] = byte(rng.IntN(256))
	}

	shards, err := BuildVideoShards(77, -1234, true, false, data, 0.2)
	if err != nil {
		t.Fatalf("BuildVideoShards: %v", err)
	}
	// Group 0: k=64, r=ceil(64*0.2)=13 -> 77 shards.
	// Group 1: k=2, r=min(16,2,ceil(2*0.2))=1 -> 3 shards.
	if len(shards) != 80 {
		t.Fatalf("got %d shards, want 80", len(shards))
	}
	group0 := shards[:77]
	group1 := shards[77:]
	for i, sh := range group0 {
		if sh.GroupID != 0 || sh.ShardIndex != uint16(i) || sh.GroupDataShards != 64 || sh.GroupParityShards != 13 {
			t.Fatalf("group 0 shard %d has wrong fields: %+v", i, sh)
		}
		if sh.PTSMicros != -1234 || !sh.Keyframe || sh.Config || sh.FrameSize != uint32(len(data)) {
			t.Fatalf("group 0 shard %d has wrong header fields", i)
		}
	}
	for i, sh := range group1 {
		if sh.GroupID != 1 || sh.ShardIndex != uint16(i) || sh.GroupDataShards != 2 || sh.GroupParityShards != 1 {
			t.Fatalf("group 1 shard %d has wrong fields: %+v", i, sh)
		}
		if sh.PTSMicros != -1234 || !sh.Keyframe || sh.Config || sh.FrameSize != uint32(len(data)) {
			t.Fatalf("group 1 shard %d has wrong header fields", i)
		}
	}

	// Group 0: lose two data shards, the last data shard, and three parity
	// shards (6 losses <= 13 parity). Group 1: lose its only data shard index 0
	// so it must be rebuilt from one data shard plus the parity shard.
	drop0 := map[uint16]bool{0: true, 1: true, 63: true, 64: true, 70: true, 76: true}
	drop1 := map[uint16]bool{0: true}

	rec0 := videoTestRecoverGroup(t, group0, drop0)
	rec1 := videoTestRecoverGroup(t, group1, drop1)
	got := append(rec0, rec1...)
	if len(got) < len(data) {
		t.Fatalf("reassembled %d bytes, want at least %d", len(got), len(data))
	}
	got = got[:shards[0].FrameSize]
	if !bytes.Equal(got, data) {
		t.Fatal("reassembled frame differs from original data")
	}
}

func TestBuildVideoShardsInvalid(t *testing.T) {
	if _, err := BuildVideoShards(1, 0, false, false, nil, 0); err == nil {
		t.Fatal("empty frame succeeded")
	}
	if _, err := BuildVideoShards(1, 0, false, false, []byte{}, 0); err == nil {
		t.Fatal("empty frame slice succeeded")
	}
	data := []byte("payload")
	for _, ratio := range []float64{-0.01, -1, 1.01, 2, math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, err := BuildVideoShards(1, 0, false, false, data, ratio); err == nil {
			t.Fatalf("fecRatio %v succeeded, want error", ratio)
		}
	}
	for _, ratio := range []float64{0, 0.0001, 0.33, 1} {
		if _, err := BuildVideoShards(1, 0, false, false, data, ratio); err != nil {
			t.Fatalf("fecRatio %v failed: %v", ratio, err)
		}
	}
}

func TestEncodeVideoShardInvalid(t *testing.T) {
	base := VideoShard{
		FrameID:           1,
		PTSMicros:         2,
		Keyframe:          true,
		GroupID:           0,
		ShardIndex:        0,
		GroupDataShards:   1,
		GroupParityShards: 0,
		FrameSize:         10,
		Data:              make([]byte, VideoShardSize),
	}
	mutate := []struct {
		name string
		fn   func(*VideoShard)
	}{
		{name: "nil_data", fn: func(s *VideoShard) { s.Data = nil }},
		{name: "short_data", fn: func(s *VideoShard) { s.Data = make([]byte, VideoShardSize-1) }},
		{name: "long_data", fn: func(s *VideoShard) { s.Data = make([]byte, VideoShardSize+1) }},
		{name: "zero_frame_size", fn: func(s *VideoShard) { s.FrameSize = 0 }},
		{name: "zero_k", fn: func(s *VideoShard) { s.GroupDataShards = 0 }},
		{name: "k_too_large", fn: func(s *VideoShard) { s.GroupDataShards = 65 }},
		{name: "k_overflow", fn: func(s *VideoShard) { s.GroupDataShards = 65535 }},
		{name: "r_too_large", fn: func(s *VideoShard) { s.GroupParityShards = 17 }},
		{name: "index_out_of_range", fn: func(s *VideoShard) { s.ShardIndex = 1 }},
		{name: "index_with_parity_range", fn: func(s *VideoShard) {
			s.GroupDataShards = 2
			s.GroupParityShards = 2
			s.ShardIndex = 4
		}},
		{name: "parity_mismatch_flag_set", fn: func(s *VideoShard) { s.Parity = true }},
		{name: "parity_mismatch_flag_clear", fn: func(s *VideoShard) {
			s.GroupDataShards = 2
			s.GroupParityShards = 1
			s.ShardIndex = 2
			s.Parity = false
		}},
	}
	for _, tc := range mutate {
		t.Run(tc.name, func(t *testing.T) {
			sh := base
			tc.fn(&sh)
			if _, err := EncodeVideoShard(sh); err == nil {
				t.Fatalf("EncodeVideoShard(%s) succeeded, want error", tc.name)
			}
		})
	}
	if _, err := EncodeVideoShard(base); err != nil {
		t.Fatalf("valid base shard rejected: %v", err)
	}
}

func TestDecodeVideoShardInvalid(t *testing.T) {
	baseShard := VideoShard{
		FrameID:           5,
		PTSMicros:         6,
		Keyframe:          true,
		GroupID:           3,
		ShardIndex:        0,
		GroupDataShards:   1,
		GroupParityShards: 0,
		FrameSize:         10,
		Data:              make([]byte, VideoShardSize),
	}
	raw, err := EncodeVideoShard(baseShard)
	if err != nil {
		t.Fatalf("EncodeVideoShard base: %v", err)
	}

	withK2 := baseShard
	withK2.GroupDataShards = 2
	withK2.GroupParityShards = 1
	rawK2Data, err := EncodeVideoShard(withK2)
	if err != nil {
		t.Fatalf("EncodeVideoShard k=2: %v", err)
	}
	withK2Parity := withK2
	withK2Parity.ShardIndex = 2
	withK2Parity.Parity = true
	rawK2Parity, err := EncodeVideoShard(withK2Parity)
	if err != nil {
		t.Fatalf("EncodeVideoShard k=2 parity: %v", err)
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
		{name: "truncated", fn: func() []byte { return clone(raw[:len(raw)-1]) }},
		{name: "too_long", fn: func() []byte { return append(clone(raw), 0) }},
		{name: "reserved13", fn: func() []byte { b := clone(raw); b[13] = 1; return b }},
		{name: "reserved26", fn: func() []byte { b := clone(raw); b[26] = 1; return b }},
		{name: "reserved27", fn: func() []byte { b := clone(raw); b[27] = 0x80; return b }},
		{name: "unknown_flag", fn: func() []byte { b := clone(raw); b[12] |= 0x08; return b }},
		{name: "zero_frame_size", fn: func() []byte { b := clone(raw); copy(b[22:26], []byte{0, 0, 0, 0}); return b }},
		{name: "zero_k", fn: func() []byte { b := clone(raw); copy(b[18:20], []byte{0, 0}); return b }},
		{name: "k_too_large", fn: func() []byte { b := clone(raw); copy(b[18:20], []byte{0, 65}); return b }},
		{name: "r_too_large", fn: func() []byte { b := clone(raw); copy(b[20:22], []byte{0, 17}); return b }},
		{name: "index_out_of_range", fn: func() []byte { b := clone(raw); copy(b[16:18], []byte{0, 1}); return b }},
		{name: "parity_flag_clear_on_parity", fn: func() []byte { b := clone(rawK2Parity); b[12] &^= 0x04; return b }},
		{name: "parity_flag_set_on_data", fn: func() []byte { b := clone(rawK2Data); b[12] |= 0x04; return b }},
		{name: "index_beyond_k2", fn: func() []byte { b := clone(rawK2Data); copy(b[16:18], []byte{0, 3}); return b }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeVideoShard(tc.fn()); err == nil {
				t.Fatalf("DecodeVideoShard(%s) succeeded, want error", tc.name)
			}
		})
	}

	// Sanity: both k=2 shards decode correctly before mutation.
	decData, err := DecodeVideoShard(rawK2Data)
	if err != nil {
		t.Fatalf("DecodeVideoShard k=2 data: %v", err)
	}
	if !reflect.DeepEqual(decData, withK2) {
		t.Fatalf("k=2 data roundtrip mismatch: %+v vs %+v", decData, withK2)
	}
	decParity, err := DecodeVideoShard(rawK2Parity)
	if err != nil {
		t.Fatalf("DecodeVideoShard k=2 parity: %v", err)
	}
	if !reflect.DeepEqual(decParity, withK2Parity) {
		t.Fatalf("k=2 parity roundtrip mismatch: %+v vs %+v", decParity, withK2Parity)
	}
}
