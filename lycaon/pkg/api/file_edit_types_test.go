package api_test

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func write(path, before, after string) api.FileEditSnapshot {
	return api.FileEditSnapshot{RootID: "r1", Path: path, Before: &before, After: after}
}

func create(path, after string) api.FileEditSnapshot {
	return api.FileEditSnapshot{RootID: "r1", Path: path, After: after}
}

func remove(path, before string) api.FileEditSnapshot {
	return api.FileEditSnapshot{RootID: "r1", Path: path, Before: &before, Deleted: true}
}

// describe renders an edit as path:before>after, with "-" for an absent side.
func describe(edits []api.FileEditSnapshot) string {
	var parts []string
	for _, edit := range edits {
		before, after := "-", edit.After
		if edit.Before != nil {
			before = *edit.Before
		}
		if edit.Deleted {
			after = "-"
		}
		parts = append(parts, fmt.Sprintf("%s/%s:%s>%s", edit.RootID, edit.Path, before, after))
	}
	return strings.Join(parts, " ")
}

// A result holds one edit per file, from the text before the call's first
// write to the text after its last, whatever order the writes are recorded in.
func TestRecordFileEditHoldsOneEditPerFile(t *testing.T) {
	other := write("a.go", "1", "2")
	other.RootID = "r2"
	for name, tc := range map[string]struct {
		writes []api.FileEditSnapshot
		want   string
	}{
		"files keep first-write order":       {[]api.FileEditSnapshot{write("a.go", "1", "2"), write("b.go", "x", "y"), write("a.go", "2", "3")}, "r1/a.go:1>3 r1/b.go:x>y"},
		"a later write recorded first":       {[]api.FileEditSnapshot{write("a.go", "2", "3"), write("a.go", "1", "2")}, "r1/a.go:1>3"},
		"a round trip recorded in order":     {[]api.FileEditSnapshot{write("a.go", "1", "2"), write("a.go", "2", "1")}, ""},
		"created then removed":               {[]api.FileEditSnapshot{create("tmp.txt", "x"), remove("tmp.txt", "x")}, ""},
		"removed then created":               {[]api.FileEditSnapshot{remove("a.go", "1"), create("a.go", "2")}, "r1/a.go:1>2"},
		"created then written":               {[]api.FileEditSnapshot{create("a.go", "1"), write("a.go", "1", "2")}, "r1/a.go:->2"},
		"a write that changes nothing":       {[]api.FileEditSnapshot{write("a.go", "1", "1")}, ""},
		"a change made between two writes":   {[]api.FileEditSnapshot{write("a.go", "1", "2"), write("a.go", "5", "6")}, "r1/a.go:1>2 r1/a.go:5>6"},
		"the same path in two roots":         {[]api.FileEditSnapshot{write("a.go", "1", "2"), other}, "r1/a.go:1>2 r2/a.go:1>2"},
		"a write continuing a restored file": {[]api.FileEditSnapshot{write("a.go", "1", "2"), remove("a.go", "2"), create("a.go", "3")}, "r1/a.go:1>3"},
	} {
		t.Run(name, func(t *testing.T) {
			var edits []api.FileEditSnapshot
			for _, edit := range tc.writes {
				var held bool
				if edits, held = api.RecordFileEdit(edits, edit); !held {
					t.Fatalf("%s was not held", describe([]api.FileEditSnapshot{edit}))
				}
			}
			if got := describe(edits); got != tc.want {
				t.Fatalf("held %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRecordFileEditBoundsFilesAndText(t *testing.T) {
	record := func(edits []api.FileEditSnapshot, omitted int, edit api.FileEditSnapshot) ([]api.FileEditSnapshot, int) {
		edits, held := api.RecordFileEdit(edits, edit)
		if !held {
			omitted++
		}
		return edits, omitted
	}
	var edits []api.FileEditSnapshot
	omitted := 0
	for i := range api.MaxFileEdits + 3 {
		edits, omitted = record(edits, omitted, create(fmt.Sprintf("%d.go", i), "x"))
	}
	if len(edits) != api.MaxFileEdits || omitted != 3 {
		t.Fatalf("held %d edits and omitted %d, want %d and 3", len(edits), omitted, api.MaxFileEdits)
	}
	// A held file keeps following its later writes at the bound.
	edits, omitted = record(edits, omitted, write("0.go", "x", "y"))
	if edits[0].After != "y" || omitted != 3 {
		t.Fatalf("a held file stopped at the bound: %s, omitted %d", describe(edits[:1]), omitted)
	}

	half := strings.Repeat("a", api.MaxFileEditBytes/2)
	var large []api.FileEditSnapshot
	omitted = 0
	for _, edit := range []api.FileEditSnapshot{create("one.txt", half), create("two.txt", half), create("three.txt", "x")} {
		large, omitted = record(large, omitted, edit)
	}
	if len(large) != 2 || omitted != 1 {
		t.Fatalf("held %d edits and omitted %d past the text bound, want 2 and 1", len(large), omitted)
	}
}

func heldFileEditBytes(edits []api.FileEditSnapshot) int {
	total := 0
	for _, edit := range edits {
		total += len(edit.After)
		if edit.Before != nil {
			total += len(*edit.Before)
		}
	}
	return total
}

// Named boundary example: two coalescing edits to the same path that cross
// MaxFileEditBytes by one byte must evict the coalesced edit, report not held,
// and count the file as omitted once even if further edits arrive.
func TestRecordFileEditCoalescingAtBoundaryEvictsAndCountsOnce(t *testing.T) {
	halfBefore := strings.Repeat("a", api.MaxFileEditBytes/2)
	halfAfter := strings.Repeat("b", api.MaxFileEditBytes-len(halfBefore))
	overAfter := strings.Repeat("c", api.MaxFileEditBytes-len(halfBefore)+1)

	var edits []api.FileEditSnapshot
	var held bool
	edits, held = api.RecordFileEdit(edits, write("boundary.txt", halfBefore, halfAfter))
	if !held || len(edits) != 1 || heldFileEditBytes(edits) != api.MaxFileEditBytes {
		t.Fatalf("after first edit: held=%v count=%d bytes=%d, want true, 1, %d", held, len(edits), heldFileEditBytes(edits), api.MaxFileEditBytes)
	}

	// Second edit continues the first and pushes before+after to MaxFileEditBytes+1.
	edits, held = api.RecordFileEdit(edits, write("boundary.txt", halfAfter, overAfter))
	if held {
		t.Fatalf("second coalescing edit past MaxFileEditBytes was held: bytes=%d limit=%d", heldFileEditBytes(edits), api.MaxFileEditBytes)
	}
	if len(edits) != 0 || heldFileEditBytes(edits) != 0 {
		t.Fatalf("coalesced overflow left %d edits (%d bytes), want 0", len(edits), heldFileEditBytes(edits))
	}

	// Reverse-order coalescing (earlier write recorded later) also enforces MaxFileEditBytes.
	var reverse []api.FileEditSnapshot
	reverse, held = api.RecordFileEdit(reverse, write("rev.txt", "b", "c"))
	if !held {
		t.Fatal("small edit not held")
	}
	reverse, held = api.RecordFileEdit(reverse, write("rev.txt", strings.Repeat("a", api.MaxFileEditBytes), "b"))
	if held || len(reverse) != 0 || heldFileEditBytes(reverse) != 0 {
		t.Fatalf("reverse coalescing overflow: held=%v len=%d bytes=%d, want false, 0, 0", held, len(reverse), heldFileEditBytes(reverse))
	}

	// With count-once omission tracking, subsequent edits to the omitted path
	// are neither re-added nor double-counted.
	var tracker api.OmittedFileEdits
	var tracked []api.FileEditSnapshot
	omitted := 0
	tracked, omitted = tracker.Record(tracked, omitted, write("boundary.txt", halfBefore, halfAfter))
	if len(tracked) != 1 || omitted != 0 {
		t.Fatalf("step 1: held=%d omitted=%d, want 1 and 0", len(tracked), omitted)
	}
	tracked, omitted = tracker.Record(tracked, omitted, write("boundary.txt", halfAfter, overAfter))
	if len(tracked) != 0 || omitted != 1 || heldFileEditBytes(tracked) > api.MaxFileEditBytes {
		t.Fatalf("step 2: held=%d omitted=%d bytes=%d, want 0, 1, <=%d", len(tracked), omitted, heldFileEditBytes(tracked), api.MaxFileEditBytes)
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

// I5 property: over generated sequences of snapshots (including repeated
// coalescing edits to the same path, reverts to original text, and deletions),
// after every step total held bytes <= MaxFileEditBytes, held count <= MaxFileEdits,
// and held + omitted == distinct files whose final text differs from first text.
func TestRecordFileEditInvariantI5Property(t *testing.T) {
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
		var tracker api.OmittedFileEdits
		omitted := 0
		history := make(map[api.FileEditKey]*fileHistory)

		steps := 120
		for step := range steps {
			root := roots[rng.IntN(len(roots))]
			path := fmt.Sprintf("f%d.txt", rng.IntN(numPaths))
			key := api.FileEditKey{RootID: root, Path: path}

			h, exists := history[key]
			if !exists {
				// Start either absent or present with some initial text.
				var init fileState
				if rng.IntN(2) == 0 {
					init = fileState{present: true, text: randomSizedText(rng, api.MaxFileEditBytes)}
				}
				h = &fileHistory{initial: init, current: init}
				history[key] = h
			}

			// Choose next state: revert to initial, delete, or write new text.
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
			if gotBytes := heldFileEditBytes(edits); gotBytes > api.MaxFileEditBytes {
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
		}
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
