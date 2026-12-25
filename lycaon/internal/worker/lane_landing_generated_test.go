//go:build !race

package worker_test

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// The histories run nothing side by side, so the race build leaves them out.
func TestI9GeneratedHistoriesLandAsTheFinalResultAlone(t *testing.T) {
	for seed := uint64(1); seed <= 8; seed++ {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			runI9GeneratedSequence(t, seed)
		})
	}
}

func generateI9Plan(seed uint64, initial map[string][]byte) ([][]i9Op, []i9BetweenAction) {
	files := []string{"f0.txt", "f1.txt", "f2.txt", "sub/nested.txt"}
	rng := rand.New(rand.NewPCG(seed, seed*19+3))
	rounds := make([][]i9Op, 3)
	between := make([]i9BetweenAction, 2)
	firstSlot := []i9BetweenAction{
		i9BetweenNormal,
		i9BetweenNoOpRound,
		i9BetweenRejectContinue,
		i9BetweenEvictRebuild,
		i9BetweenRestart,
		i9BetweenLandAfterNextSeals,
	}
	secondSlot := []i9BetweenAction{
		i9BetweenEvictRebuild,
		i9BetweenRestart,
		i9BetweenLandAfterNextSeals,
		i9BetweenNoOpRound,
		i9BetweenNormal,
	}
	for r := range rounds {
		for range 2 {
			name := files[rng.IntN(len(files))]
			switch rng.IntN(7) {
			case 0:
				rounds[r] = append(rounds[r], i9Op{kind: i9OpDelete, file: name})
			case 1:
				if orig, ok := initial[name]; ok {
					rounds[r] = append(rounds[r], i9Op{kind: i9OpWrite, file: name, body: string(orig)})
				} else {
					rounds[r] = append(rounds[r], i9Op{kind: i9OpMkdirFile, file: name, body: fmt.Sprintf("r%d-s%d\n", r, seed)})
				}
			case 2:
				rounds[r] = append(rounds[r], i9Op{kind: i9OpRename, file: "f1.txt", target: fmt.Sprintf("moved-%d.txt", r)})
			case 3:
				rounds[r] = append(rounds[r], i9Op{kind: i9OpSymlink, file: "link.txt", target: "f0.txt"})
			case 4:
				rounds[r] = append(rounds[r], i9Op{kind: i9OpCommit})
			default:
				rounds[r] = append(rounds[r], i9Op{kind: i9OpWrite, file: name, body: fmt.Sprintf("a%d\nb%d\nc%d\n", r+1, rng.IntN(5), seed)})
			}
		}
		if r == 0 {
			between[r] = firstSlot[int(seed-1)%len(firstSlot)]
		} else if r < len(between) {
			between[r] = secondSlot[int(seed-1)%len(secondSlot)]
		}
	}
	return rounds, between
}

func runI9GeneratedSequence(t *testing.T, seed uint64) {
	t.Helper()
	initial := map[string][]byte{
		"f0.txt": []byte("a0\nb0\nc0\n"),
		"f1.txt": []byte("x0\ny0\nz0\n"),
	}
	rounds, between := generateI9Plan(seed, initial)
	seq := executeI9Sequence(t, seed, initial, rounds, between, true)
	finalOnly := executeI9Sequence(t, seed, initial, rounds, between, false)
	assertTreeByteIdentical(t, fmt.Sprintf("seed %d", seed), finalOnly, seq)
}
