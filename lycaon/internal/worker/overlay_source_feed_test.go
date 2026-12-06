package worker

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func heldPromotionBytes(files []api.FileEditSnapshot) int {
	total := 0
	for _, f := range files {
		total += len(f.After)
		if f.Before != nil {
			total += len(*f.Before)
		}
	}
	return total
}

// I5 property for OverlayPromotion.Files and FilesOmitted: over generated
// sequences of snapshots (including repeated coalescing edits, reverts to
// original text, and deletions), after every step total held bytes <=
// MaxFileEditBytes, held count <= MaxFileEdits, and held + files_omitted ==
// distinct files whose final text differs from their first text.
func TestPromotionSourceFactsInvariantI5Property(t *testing.T) {
	type fileState struct {
		present bool
		text    string
	}
	type fileHistory struct {
		initial fileState
		current fileState
	}

	rng := rand.New(rand.NewPCG(0xB805, 0x0505))
	roots := []string{"r1", "r2"}
	numPaths := api.MaxFileEdits + 10

	randomText := func() string {
		var size int
		switch rng.IntN(6) {
		case 0:
			size = 0
		case 1:
			size = 1 + rng.IntN(32)
		case 2:
			size = api.MaxFileEditBytes / 8
		case 3:
			size = api.MaxFileEditBytes/2 + rng.IntN(3) - 1
		case 4:
			size = api.MaxFileEditBytes + rng.IntN(3) - 1
		default:
			size = api.MaxFileEditBytes + api.MaxFileEditBytes/4
		}
		if size < 0 {
			size = 0
		}
		return strings.Repeat(string(byte('a'+rng.IntN(26))), size)
	}

	for trial := range 20 {
		var facts promotionSourceFacts
		history := make(map[api.FileEditKey]*fileHistory)

		for step := range 100 {
			root := roots[rng.IntN(len(roots))]
			path := fmt.Sprintf("p%d.txt", rng.IntN(numPaths))
			key := api.FileEditKey{RootID: root, Path: path}

			h, exists := history[key]
			if !exists {
				var init fileState
				if rng.IntN(2) == 0 {
					init = fileState{present: true, text: randomText()}
				}
				h = &fileHistory{initial: init, current: init}
				history[key] = h
			}

			var next fileState
			switch rng.IntN(10) {
			case 0, 1:
				next = h.initial
			case 2:
				next = fileState{present: false}
			default:
				next = fileState{present: true, text: randomText()}
			}

			snap := api.FileEditSnapshot{RootID: root, Path: path}
			if h.current.present {
				before := h.current.text
				snap.Before = &before
			}
			if next.present {
				snap.After = next.text
			} else {
				snap.Deleted = true
			}
			h.current = next

			facts.recordFile(snap)
			promo := facts.overlayPromotion()

			var heldFiles []api.FileEditSnapshot
			var omitted int
			if promo != nil {
				heldFiles = promo.Files
				omitted = promo.FilesOmitted
			}

			if gotBytes := heldPromotionBytes(heldFiles); gotBytes > api.MaxFileEditBytes {
				t.Fatalf("trial %d step %d: held promotion bytes %d > MaxFileEditBytes %d", trial, step, gotBytes, api.MaxFileEditBytes)
			}
			if len(heldFiles) > api.MaxFileEdits {
				t.Fatalf("trial %d step %d: held promotion count %d > MaxFileEdits %d", trial, step, len(heldFiles), api.MaxFileEdits)
			}
			changed := 0
			for _, fh := range history {
				if fh.initial != fh.current {
					changed++
				}
			}
			if len(heldFiles)+omitted != changed {
				t.Fatalf("trial %d step %d: held(%d)+files_omitted(%d)=%d != distinct changed(%d)",
					trial, step, len(heldFiles), omitted, len(heldFiles)+omitted, changed)
			}
		}
	}
}
