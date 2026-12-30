package transport

import (
	"errors"
	"fmt"
	"sort"
)

const (
	// fecPoly is the GF(256) reduction polynomial x^8 + x^4 + x^3 + x^2 + 1.
	fecPoly = 0x11d
	// fecMaxTotalShards is the largest k+r supported by GF(256) Cauchy matrices:
	// the field values r..r+k-1 must stay below 256.
	fecMaxTotalShards = 255
)

var (
	fecExp [512]byte
	fecLog [256]byte
)

func init() {
	x := 1
	for i := range 255 {
		fecExp[i] = byte(x)
		fecLog[byte(x)] = byte(i)
		x <<= 1
		if x&0x100 != 0 {
			x ^= fecPoly
		}
	}
	for i := 255; i < len(fecExp); i++ {
		fecExp[i] = fecExp[i-255]
	}
}

// fecMul multiplies two field elements in GF(256).
func fecMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return fecExp[int(fecLog[a])+int(fecLog[b])]
}

// fecInv returns the multiplicative inverse of a nonzero field element.
func fecInv(a byte) byte {
	if a == 0 {
		return 0
	}
	return fecExp[255-int(fecLog[a])]
}

// fecParityCoef is the systematic Cauchy matrix coefficient for parity row i
// and data column j: inv(i XOR (r+j)).
func fecParityCoef(i, r, j int) byte {
	return fecInv(byte(i) ^ byte(r+j))
}

// RSEncode computes parityShards parity shards over the systematic Cauchy
// Reed-Solomon matrix. All data shards must have the same non-zero length; the
// returned parity shards have that same length.
func RSEncode(dataShards [][]byte, parityShards int) ([][]byte, error) {
	k := len(dataShards)
	if k < 1 {
		return nil, errors.New("transport: FEC requires at least one data shard")
	}
	if parityShards < 0 {
		return nil, fmt.Errorf("transport: negative parity shard count %d", parityShards)
	}
	if k+parityShards > fecMaxTotalShards {
		return nil, fmt.Errorf("transport: too many FEC shards: %d data + %d parity exceeds %d", k, parityShards, fecMaxTotalShards)
	}
	shardLen := len(dataShards[0])
	if shardLen < 1 {
		return nil, errors.New("transport: FEC shard length must be positive")
	}
	for i := 1; i < k; i++ {
		if len(dataShards[i]) != shardLen {
			return nil, fmt.Errorf("transport: data shard %d length %d differs from %d", i, len(dataShards[i]), shardLen)
		}
	}

	r := parityShards
	parity := make([][]byte, r)
	if r == 0 {
		return parity, nil
	}
	for i := range r {
		row := make([]byte, shardLen)
		for j := range k {
			coef := fecParityCoef(i, r, j)
			if coef == 0 {
				continue
			}
			src := dataShards[j]
			for b := range shardLen {
				row[b] ^= fecMul(coef, src[b])
			}
		}
		parity[i] = row
	}
	return parity, nil
}

// RSDecode recovers the k data shards from any k of the k+r shards in shards.
// Index i < k is data shard i; index k+i is parity shard i. The returned slice
// always holds k shards of shardLen bytes, ordered by data shard index.
func RSDecode(shards map[int][]byte, dataShards, parityShards int, shardLen int) ([][]byte, error) {
	k := dataShards
	r := parityShards
	if k < 1 {
		return nil, errors.New("transport: FEC requires at least one data shard")
	}
	if r < 0 {
		return nil, fmt.Errorf("transport: negative parity shard count %d", r)
	}
	if k+r > fecMaxTotalShards {
		return nil, fmt.Errorf("transport: too many FEC shards: %d data + %d parity exceeds %d", k, r, fecMaxTotalShards)
	}
	if shardLen < 1 {
		return nil, errors.New("transport: FEC shard length must be positive")
	}
	if len(shards) < k {
		return nil, fmt.Errorf("transport: have %d shards, need %d", len(shards), k)
	}
	indices := make([]int, 0, len(shards))
	for idx, sh := range shards {
		if idx < 0 || idx >= k+r {
			return nil, fmt.Errorf("transport: shard index %d out of range [0,%d)", idx, k+r)
		}
		if len(sh) != shardLen {
			return nil, fmt.Errorf("transport: shard %d length %d, want %d", idx, len(sh), shardLen)
		}
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	chosen := indices[:k]

	// Build the augmented k x 2k matrix [M | I]. Row t of M describes the
	// available shard chosen[t] as a linear combination of the k data shards.
	aug := make([][]byte, k)
	for row := range k {
		aug[row] = make([]byte, 2*k)
		idx := chosen[row]
		if idx < k {
			aug[row][idx] = 1
		} else {
			i := idx - k
			for j := range k {
				aug[row][j] = fecParityCoef(i, r, j)
			}
		}
		aug[row][k+row] = 1
	}

	// Gauss-Jordan elimination over GF(256); the right half becomes M^-1.
	cols := 2 * k
	for col := range k {
		pivot := -1
		for row := col; row < k; row++ {
			if aug[row][col] != 0 {
				pivot = row
				break
			}
		}
		if pivot < 0 {
			return nil, errors.New("transport: singular FEC matrix")
		}
		if pivot != col {
			aug[pivot], aug[col] = aug[col], aug[pivot]
		}
		pv := fecInv(aug[col][col])
		if pv != 1 {
			for c := range cols {
				aug[col][c] = fecMul(pv, aug[col][c])
			}
		}
		for row := range k {
			if row == col {
				continue
			}
			f := aug[row][col]
			if f == 0 {
				continue
			}
			for c := range cols {
				aug[row][c] ^= fecMul(f, aug[col][c])
			}
		}
	}

	data := make([][]byte, k)
	for j := range k {
		out := make([]byte, shardLen)
		for t := range k {
			coef := aug[j][k+t]
			if coef == 0 {
				continue
			}
			src := shards[chosen[t]]
			for b := range shardLen {
				out[b] ^= fecMul(coef, src[b])
			}
		}
		data[j] = out
	}
	return data, nil
}
