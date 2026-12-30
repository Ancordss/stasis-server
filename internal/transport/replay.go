package transport

import "sync"

// ReplayWindow tracks recently seen sequence numbers with a fixed 1024-entry
// sliding window. It is safe for concurrent use.
type ReplayWindow struct {
	mu     sync.Mutex
	maxSeq uint64
	bits   [16]uint64
}

const replayWindowSize = 1024

// NewReplayWindow returns an empty replay window.
func NewReplayWindow() *ReplayWindow {
	return &ReplayWindow{}
}

// Allow reports whether seq is acceptable and, if so, records it. It rejects
// seq 0, duplicates, and sequences older than maxSeq-1023.
func (w *ReplayWindow) Allow(seq uint64) bool {
	if seq == 0 {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	if seq > w.maxSeq {
		diff := seq - w.maxSeq
		if diff >= replayWindowSize {
			w.bits = [16]uint64{}
		} else {
			shift := int(diff)
			wordShift := shift / 64
			bitShift := uint(shift % 64)
			for i := len(w.bits) - 1; i >= 0; i-- {
				var v uint64
				if i >= wordShift {
					v = w.bits[i-wordShift] << bitShift
					if bitShift != 0 && i-wordShift-1 >= 0 {
						v |= w.bits[i-wordShift-1] >> (64 - bitShift)
					}
				}
				w.bits[i] = v
			}
		}
		w.maxSeq = seq
		w.bits[0] |= 1
		return true
	}

	age := w.maxSeq - seq
	if age >= replayWindowSize {
		return false
	}
	word := age / 64
	bit := uint(age % 64)
	mask := uint64(1) << bit
	if w.bits[word]&mask != 0 {
		return false
	}
	w.bits[word] |= mask
	return true
}
