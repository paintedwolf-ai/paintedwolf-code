package fileedit_test

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fileedit"
	"github.com/lycaon/lycaon/pkg/api"
)

func write(path, before, after string) api.FileEditSnapshot {
	return api.FileEditSnapshot{RootID: "r1", Path: path, Before: &before, After: after}
}

func heldBytes(edits []api.FileEditSnapshot) int {
	total := 0
	for _, edit := range edits {
		total += len(edit.After)
		if edit.Before != nil {
			total += len(*edit.Before)
		}
	}
	return total
}

func TestOmittedBoundaryCoalescingCountsOnceAndClearsOnRevert(t *testing.T) {
	halfBefore := strings.Repeat("a", api.MaxFileEditBytes/2)
	halfAfter := strings.Repeat("b", api.MaxFileEditBytes-len(halfBefore))
	overAfter := strings.Repeat("c", api.MaxFileEditBytes-len(halfBefore)+1)

	var tracker fileedit.Omitted
	var tracked []api.FileEditSnapshot
	omitted := 0
	tracked, omitted = tracker.Record(tracked, omitted, write("boundary.txt", halfBefore, halfAfter))
	if len(tracked) != 1 || omitted != 0 {
		t.Fatalf("step 1: held=%d omitted=%d, want 1 and 0", len(tracked), omitted)
	}
	tracked, omitted = tracker.Record(tracked, omitted, write("boundary.txt", halfAfter, overAfter))
	if len(tracked) != 0 || omitted != 1 || heldBytes(tracked) > api.MaxFileEditBytes {
		t.Fatalf("step 2: held=%d omitted=%d bytes=%d, want 0, 1, <=%d", len(tracked), omitted, heldBytes(tracked), api.MaxFileEditBytes)
	}
	// A small follow-up edit must not re-add the omitted file or increment omitted.
	tracked, omitted = tracker.Record(tracked, omitted, write("boundary.txt", overAfter, "tiny"))
	if len(tracked) != 0 || omitted != 1 {
		t.Fatalf("step 3: held=%d omitted=%d, want 0 and 1", len(tracked), omitted)
	}
	// Returning the omitted file to its original text clears its omission count.
	tracked, omitted = tracker.Record(tracked, omitted, write("boundary.txt", "tiny", halfBefore))
	if len(tracked) != 0 || omitted != 0 {
		t.Fatalf("step 4 (revert to original): held=%d omitted=%d, want 0 and 0", len(tracked), omitted)
	}
}

func TestOmittedBridgedOverflowCapturesFullEndpointsAndClearsOnRevert(t *testing.T) {
	var tracker fileedit.Omitted
	var tracked []api.FileEditSnapshot
	omitted := 0

	// Non-overflowing bridge (A->B, C->D, then B->C) coalesces to one held edit.
	tracked, omitted = tracker.Record(tracked, omitted, write("small.txt", "A", "B"))
	tracked, omitted = tracker.Record(tracked, omitted, write("small.txt", "C", "D"))
	tracked, omitted = tracker.Record(tracked, omitted, write("small.txt", "B", "C"))
	if len(tracked) != 1 || omitted != 0 || tracked[0].Before == nil || *tracked[0].Before != "A" || tracked[0].After != "D" {
		t.Fatalf("small bridge: held=%+v omitted=%d, want single A->D and omitted=0", tracked, omitted)
	}

	// After bridging (A->B, C->D, B->C into A->D), a later overflowing
	// extension (D->tooBig) evicts the bridged entry, counts omitted once, and
	// tracks {first: A, last: tooBig} so reverting tooBig->A clears omission.
	tooBig := strings.Repeat("z", api.MaxFileEditBytes)
	var overTracker fileedit.Omitted
	var over []api.FileEditSnapshot
	overOmitted := 0
	over, overOmitted = overTracker.Record(over, overOmitted, write("big.txt", "A", "B"))
	over, overOmitted = overTracker.Record(over, overOmitted, write("big.txt", "C", "D"))
	over, overOmitted = overTracker.Record(over, overOmitted, write("big.txt", "B", "C"))
	if len(over) != 1 || overOmitted != 0 {
		t.Fatalf("bridged pre-overflow: held=%d omitted=%d, want 1 and 0", len(over), overOmitted)
	}
	over, overOmitted = overTracker.Record(over, overOmitted, write("big.txt", "D", tooBig))
	if len(over) != 0 || overOmitted != 1 {
		t.Fatalf("post-bridge overflow: held=%d omitted=%d, want 0 and 1", len(over), overOmitted)
	}
	over, overOmitted = overTracker.Record(over, overOmitted, write("big.txt", tooBig, "A"))
	if len(over) != 0 || overOmitted != 0 {
		t.Fatalf("revert after post-bridge overflow: held=%d omitted=%d, want 0 and 0", len(over), overOmitted)
	}
}

// I5 property: over generated sequences of snapshots (including repeated
// coalescing edits to the same path, reverts to original text, and deletions),
// after every step total held bytes <= MaxFileEditBytes, held count <= MaxFileEdits,
// and held + omitted == distinct files whose final text differs from first text.
func TestOmittedInvariantI5Property(t *testing.T) {
	type fileState struct {
		present bool
		text    string
	}
	type fileHistory struct {
		initial fileState
		current fileState
	}

	rng := rand.New(rand.NewPCG(0xB805, 0x15))
	roots := []string{"r1", "r2"}
	numPaths := api.MaxFileEdits + 12

	for trial := range 25 {
		var edits []api.FileEditSnapshot
		var tracker fileedit.Omitted
		omitted := 0
		history := make(map[fileedit.Key]*fileHistory)

		for step := range 120 {
			root := roots[rng.IntN(len(roots))]
			path := fmt.Sprintf("f%d.txt", rng.IntN(numPaths))
			key := fileedit.Key{RootID: root, Path: path}

			h, exists := history[key]
			if !exists {
				var init fileState
				if rng.IntN(2) == 0 {
					init = fileState{present: true, text: randomSizedText(rng, api.MaxFileEditBytes)}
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
				next = fileState{present: true, text: randomSizedText(rng, api.MaxFileEditBytes)}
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

			edits, omitted = tracker.Record(edits, omitted, snap)

			// Assert I5 after EVERY step.
			if gotBytes := heldBytes(edits); gotBytes > api.MaxFileEditBytes {
				t.Fatalf("trial %d step %d: held bytes %d > MaxFileEditBytes %d", trial, step, gotBytes, api.MaxFileEditBytes)
			}
			if len(edits) > api.MaxFileEdits {
				t.Fatalf("trial %d step %d: held count %d > MaxFileEdits %d", trial, step, len(edits), api.MaxFileEdits)
			}
			changed := 0
			for _, fh := range history {
				if fh.initial != fh.current {
					changed++
				}
			}
			if len(edits)+omitted != changed {
				t.Fatalf("trial %d step %d: held(%d)+omitted(%d)=%d != distinct changed(%d)",
					trial, step, len(edits), omitted, len(edits)+omitted, changed)
			}
			for _, edit := range edits {
				fh := history[fileedit.Key{RootID: edit.RootID, Path: edit.Path}]
				if fh == nil {
					t.Fatalf("trial %d step %d: held edit for unknown key %s:%s", trial, step, edit.RootID, edit.Path)
				}
				if fh.initial.present {
					if edit.Before == nil || *edit.Before != fh.initial.text {
						t.Fatalf("trial %d step %d: %s:%s Before mismatch", trial, step, edit.RootID, edit.Path)
					}
				} else if edit.Before != nil {
					t.Fatalf("trial %d step %d: %s:%s expected nil Before", trial, step, edit.RootID, edit.Path)
				}
				if fh.current.present {
					if edit.Deleted || edit.After != fh.current.text {
						t.Fatalf("trial %d step %d: %s:%s After/Deleted mismatch", trial, step, edit.RootID, edit.Path)
					}
				} else if !edit.Deleted || edit.After != "" {
					t.Fatalf("trial %d step %d: %s:%s expected Deleted=true", trial, step, edit.RootID, edit.Path)
				}
			}
		}
	}
}

func TestOmittedMergeKeepsDisconnectedHeldEdit(t *testing.T) {
	var base, other fileedit.Omitted
	edits := []api.FileEditSnapshot{write("a.txt", "A", "B")}
	tooBig := strings.Repeat("d", api.MaxFileEditBytes+1)
	var otherEdits []api.FileEditSnapshot
	otherOmitted := 0
	otherEdits, otherOmitted = other.Record(otherEdits, otherOmitted, write("a.txt", "C", tooBig))
	otherEdits, otherOmitted = other.Record(otherEdits, otherOmitted, write("a.txt", tooBig, "D"))
	if len(otherEdits) != 0 || otherOmitted != 1 {
		t.Fatalf("setup other: held=%d omitted=%d, want 0 and 1", len(otherEdits), otherOmitted)
	}

	gotEdits, gotOmitted := base.Merge(edits, 0, &other, otherOmitted)
	if len(gotEdits) != 1 {
		t.Fatalf("disconnected Merge removed held edit: held=%+v omitted=%d", gotEdits, gotOmitted)
	}
	if gotEdits[0].Before == nil || *gotEdits[0].Before != "A" || gotEdits[0].After != "B" {
		t.Fatalf("held edit endpoints = %+v, want A->B", gotEdits[0])
	}
}

func randomSizedText(rng *rand.Rand, limit int) string {
	var size int
	switch rng.IntN(6) {
	case 0:
		size = 0
	case 1:
		size = 1 + rng.IntN(32)
	case 2:
		size = limit / 8
	case 3:
		size = limit/2 + rng.IntN(3) - 1
	case 4:
		size = limit + rng.IntN(3) - 1
	default:
		size = limit + limit/4
	}
	if size < 0 {
		size = 0
	}
	ch := byte('a' + rng.IntN(26))
	return strings.Repeat(string(ch), size)
}
