package navcapture

import (
	"math/rand/v2"
	"testing"
)

// Holders come and go in any order. What the index counts as active is always
// the sum of what living holders were granted, and it ends at nothing.
func TestActiveBytesAreExactlyWhatLivingHoldersHold(t *testing.T) {
	const budget = 1 << 12
	idx := NewCaptureIndex(nil, nil, 0, budget)
	rng := rand.New(rand.NewPCG(1, 2))
	type holder struct {
		*retention
		granted  int64
		released bool
	}
	var holders []*holder
	for range 2000 {
		if len(holders) == 0 || rng.IntN(4) == 0 {
			holders = append(holders, &holder{retention: idx.newRetention()})
		}
		h := holders[rng.IntN(len(holders))]
		if rng.IntN(8) == 0 {
			h.release()
			h.granted, h.released = 0, true
		} else {
			delta := rng.Int64N(budget / 4)
			if h.grow(delta) {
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
		if got := idx.Stats().ActiveBuildBytes; got != want || got > budget {
			t.Fatalf("active bytes = %d, living holders hold %d of %d", got, want, budget)
		}
	}
	for _, h := range holders {
		h.release()
	}
	if got := idx.Stats().ActiveBuildBytes; got != 0 {
		t.Fatalf("%d bytes were never given back", got)
	}
}
