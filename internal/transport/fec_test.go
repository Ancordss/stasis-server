package transport

import (
	"bytes"
	"math/rand/v2"
	"testing"
)

// fecTestRefMul is an independent bitwise GF(256) multiply using polynomial 0x11d.
func fecTestRefMul(a, b byte) byte {
	var p byte
	for range 8 {
		if b&1 != 0 {
			p ^= a
		}
		hi := a & 0x80
		a <<= 1
		if hi != 0 {
			a ^= 0x1d
		}
		b >>= 1
	}
	return p
}

func TestGF256Arithmetic(t *testing.T) {
	if got := fecMul(2, 0x80); got != 0x1d {
		t.Fatalf("fecMul(2, 0x80) = 0x%02x, want 0x1d", got)
	}
	if got := fecMul(3, 5); got != 15 {
		t.Fatalf("fecMul(3, 5) = %d, want 15", got)
	}
	if got := fecMul(7, 0); got != 0 {
		t.Fatalf("fecMul(7, 0) = %d, want 0", got)
	}
	for a := range 256 {
		for b := range 256 {
			want := fecTestRefMul(byte(a), byte(b))
			if got := fecMul(byte(a), byte(b)); got != want {
				t.Fatalf("fecMul(%d, %d) = 0x%02x, want 0x%02x", a, b, got, want)
			}
			if got := fecMul(byte(b), byte(a)); got != want {
				t.Fatalf("fecMul not commutative for (%d, %d)", a, b)
			}
		}
	}
	if fecInv(0) != 0 {
		t.Fatalf("fecInv(0) = %d, want 0", fecInv(0))
	}
	for a := 1; a < 256; a++ {
		inv := fecInv(byte(a))
		if inv == 0 || fecMul(byte(a), inv) != 1 {
			t.Fatalf("fecInv(%d) = 0x%02x is not a multiplicative inverse", a, inv)
		}
	}
}

func fecTestData(seed int64, k, shardLen int) [][]byte {
	rng := rand.New(rand.NewPCG(uint64(seed), 0x9e3779b97f4a7c15))
	data := make([][]byte, k)
	for i := range k {
		data[i] = make([]byte, shardLen)
		for j := range shardLen {
			data[i][j] = byte(rng.IntN(256))
		}
	}
	return data
}

func fecTestAllShards(t *testing.T, data [][]byte, r int) [][]byte {
	t.Helper()
	parity, err := RSEncode(data, r)
	if err != nil {
		t.Fatalf("RSEncode(k=%d, r=%d): %v", len(data), r, err)
	}
	if len(parity) != r {
		t.Fatalf("RSEncode returned %d parity shards, want %d", len(parity), r)
	}
	shardLen := len(data[0])
	for i, p := range parity {
		if len(p) != shardLen {
			t.Fatalf("parity shard %d length %d, want %d", i, len(p), shardLen)
		}
	}
	all := make([][]byte, 0, len(data)+r)
	all = append(all, data...)
	all = append(all, parity...)
	return all
}

func fecTestCheckRecovered(t *testing.T, got, want [][]byte) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("recovered %d shards, want %d", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("recovered data shard %d differs from original", i)
		}
	}
}

func TestRSEncodeDecodeRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		k, r int
	}{
		{name: "k1_r0", k: 1, r: 0},
		{name: "k1_r1", k: 1, r: 1},
		{name: "k3_r1", k: 3, r: 1},
		{name: "k10_r3", k: 10, r: 3},
		{name: "k64_r16", k: 64, r: 16},
	}
	const shardLen = 1024

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := fecTestData(int64(tc.k*100+tc.r), tc.k, shardLen)
			all := fecTestAllShards(t, data, tc.r)
			total := tc.k + tc.r

			// Every subset of k shards (including subsets built by dropping
			// data shards, parity shards, or a mix) must recover the data.
			patterns := make([][]int, 0, 8)
			if tc.r == 0 {
				allIdx := make([]int, tc.k)
				for i := range tc.k {
					allIdx[i] = i
				}
				patterns = append(patterns, allIdx)
			} else {
				// Drop one data shard at a time, keeping all parity shards.
				for drop := range tc.k {
					keep := make([]int, 0, tc.k)
					for i := range tc.k {
						if i != drop {
							keep = append(keep, i)
						}
					}
					for i := range tc.r {
						if len(keep) == tc.k {
							break
						}
						keep = append(keep, tc.k+i)
					}
					patterns = append(patterns, keep)
				}
				// Drop multiple leading data shards, keeping parity shards.
				for drop := 1; drop <= tc.r && drop <= tc.k; drop++ {
					keep := make([]int, 0, tc.k)
					for i := drop; i < tc.k; i++ {
						keep = append(keep, i)
					}
					for i := range tc.r {
						if len(keep) == tc.k {
							break
						}
						keep = append(keep, tc.k+i)
					}
					patterns = append(patterns, keep)
				}
				// Parity-only plus minimal data where r >= k (k=1 case).
				if tc.r >= tc.k {
					keep := make([]int, 0, tc.k)
					for i := range tc.k {
						keep = append(keep, tc.k+i)
					}
					patterns = append(patterns, keep)
				}
				// Deterministic shuffled picks of exactly k shards.
				rng := rand.New(rand.NewPCG(uint64(tc.k*7+tc.r), 0x9e3779b97f4a7c15))
				for range 3 {
					perm := rng.Perm(total)
					keep := append([]int(nil), perm[:tc.k]...)
					patterns = append(patterns, keep)
				}
			}

			for _, keep := range patterns {
				shards := make(map[int][]byte, len(keep))
				for _, idx := range keep {
					shards[idx] = all[idx]
				}
				got, err := RSDecode(shards, tc.k, tc.r, shardLen)
				if err != nil {
					t.Fatalf("RSDecode(k=%d, r=%d, keep=%v): %v", tc.k, tc.r, keep, err)
				}
				fecTestCheckRecovered(t, got, data)
			}

			// Passing every available shard (more than k) must also work.
			allMap := make(map[int][]byte, total)
			for idx, sh := range all {
				allMap[idx] = sh
			}
			got, err := RSDecode(allMap, tc.k, tc.r, shardLen)
			if err != nil {
				t.Fatalf("RSDecode with all shards: %v", err)
			}
			fecTestCheckRecovered(t, got, data)

			// Dropping r+1 shards must fail when fewer than k remain.
			if tc.r > 0 {
				short := make(map[int][]byte, tc.k-1)
				for idx := range tc.k - 1 {
					short[idx] = all[idx]
				}
				if _, err := RSDecode(short, tc.k, tc.r, shardLen); err == nil {
					t.Fatalf("RSDecode succeeded with only %d of %d needed shards", len(short), tc.k)
				}
			}
		})
	}
}

func TestRSEncodeCauchyCoefficients(t *testing.T) {
	const k, r, shardLen = 2, 2, 4

	basis0 := make([][]byte, k)
	basis0[0] = make([]byte, shardLen)
	basis0[1] = make([]byte, shardLen)
	basis0[0][0] = 1
	p0, err := RSEncode(basis0, r)
	if err != nil {
		t.Fatalf("RSEncode basis0: %v", err)
	}
	for i := range r {
		want := fecInv(byte(i) ^ byte(r+0))
		if p0[i][0] != want {
			t.Fatalf("parity[%d][0] = 0x%02x, want inv(%d^%d)=0x%02x", i, p0[i][0], i, r, want)
		}
	}

	basis1 := make([][]byte, k)
	basis1[0] = make([]byte, shardLen)
	basis1[1] = make([]byte, shardLen)
	basis1[1][0] = 1
	p1, err := RSEncode(basis1, r)
	if err != nil {
		t.Fatalf("RSEncode basis1: %v", err)
	}
	for i := range r {
		want := fecInv(byte(i) ^ byte(r+1))
		if p1[i][0] != want {
			t.Fatalf("parity[%d][0] = 0x%02x, want inv(%d^%d)=0x%02x", i, p1[i][0], i, r+1, want)
		}
	}
}

func TestRSEncodeInvalidArgs(t *testing.T) {
	valid := [][]byte{make([]byte, 8), make([]byte, 8)}

	if _, err := RSEncode(nil, 0); err == nil {
		t.Fatal("RSEncode with no data shards succeeded")
	}
	if _, err := RSEncode(valid, -1); err == nil {
		t.Fatal("RSEncode with negative parity count succeeded")
	}
	if _, err := RSEncode([][]byte{make([]byte, 0)}, 1); err == nil {
		t.Fatal("RSEncode with zero-length shards succeeded")
	}
	if _, err := RSEncode([][]byte{make([]byte, 4), make([]byte, 5)}, 1); err == nil {
		t.Fatal("RSEncode with mismatched shard lengths succeeded")
	}
	many := make([][]byte, 250)
	for i := range many {
		many[i] = make([]byte, 1)
	}
	if _, err := RSEncode(many, 6); err == nil {
		t.Fatal("RSEncode with k+r=256 succeeded")
	}
	// k+r == 255 is the documented limit and must work.
	if _, err := RSEncode(many, 5); err != nil {
		t.Fatalf("RSEncode with k+r=255 failed: %v", err)
	}
}

func TestRSDecodeInvalidArgs(t *testing.T) {
	sh := func(n int) []byte { return make([]byte, n) }
	validMap := map[int][]byte{0: sh(4), 1: sh(4)}

	cases := []struct {
		name       string
		shards     map[int][]byte
		k, r, size int
	}{
		{name: "k_zero", shards: validMap, k: 0, r: 1, size: 4},
		{name: "negative_r", shards: validMap, k: 1, r: -1, size: 4},
		{name: "too_many_total", shards: validMap, k: 250, r: 6, size: 4},
		{name: "zero_shard_len", shards: validMap, k: 1, r: 1, size: 0},
		{name: "too_few_shards", shards: map[int][]byte{0: sh(4)}, k: 2, r: 1, size: 4},
		{name: "nil_map", shards: nil, k: 1, r: 1, size: 4},
		{name: "index_out_of_range", shards: map[int][]byte{0: sh(4), 3: sh(4)}, k: 2, r: 1, size: 4},
		{name: "negative_index", shards: map[int][]byte{-1: sh(4), 0: sh(4)}, k: 2, r: 1, size: 4},
		{name: "wrong_shard_len", shards: map[int][]byte{0: sh(4), 1: sh(5)}, k: 2, r: 1, size: 4},
		{name: "wrong_extra_shard_len", shards: map[int][]byte{0: sh(4), 1: sh(4), 2: sh(3)}, k: 2, r: 1, size: 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := RSDecode(tc.shards, tc.k, tc.r, tc.size); err == nil {
				t.Fatalf("RSDecode(%s) succeeded, want error", tc.name)
			}
		})
	}
}
