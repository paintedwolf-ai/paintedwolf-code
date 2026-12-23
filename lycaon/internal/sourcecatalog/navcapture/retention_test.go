package navcapture

import (
	"math/rand/v2"
	"strconv"
	"testing"
)

// Holders come and go in any order while files are cached. What the index counts
// as active is always the sum of what living holders were granted, and a request
// that is refused takes nothing from anyone.
func TestSharedMemoryIsGrantedAndGivenBackExactly(t *testing.T) {
	const budget = 1 << 12
	idx := NewCaptureIndex(nil, nil, 0, budget)
	rng := rand.New(rand.NewPCG(1, 2))
	type holder struct {
		*retention
		granted  int64
		released bool
	}
	var holders []*holder
	for step := range 2000 {
		if len(holders) == 0 || rng.IntN(4) == 0 {
			holders = append(holders, &holder{retention: idx.newRetention()})
		}
		h := holders[rng.IntN(len(holders))]
		if rng.IntN(8) == 0 {
			h.release()
			h.granted, h.released = 0, true
		} else {
			idx.mu.Lock()
			idx.storeLocked(captureCacheKey{relPath: strconv.Itoa(step)}, FileCapture{}, rng.Int64N(budget/8))
			idx.mu.Unlock()
			delta, before := rng.Int64N(budget/2), idx.Stats()
			if !h.grow(delta) {
				if after := idx.Stats(); after != before {
					t.Fatalf("a refused request changed %+v to %+v", before, after)
				}
			} else {
				if h.released {
					t.Fatal("a holder that ended was granted more bytes")
				}
				h.granted += delta
			}
		}
		var want int64
		for _, h := range holders {
			want += h.granted
		}
		if got := idx.Stats(); got.ActiveBuildBytes != want || got.Bytes > budget {
			t.Fatalf("active bytes = %d, living holders hold %d; %d of %d in use", got.ActiveBuildBytes, want, got.Bytes, budget)
		}
	}
	for _, h := range holders {
		h.release()
	}
	if got := idx.Stats().ActiveBuildBytes; got != 0 {
		t.Fatalf("%d bytes were never given back", got)
	}
}
