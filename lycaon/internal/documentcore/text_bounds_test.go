package documentcore

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// TestChangedLinesPreservesLineBounds verifies ChangedLines on empty, identical,
// and edited resident strings. For #357 (offsets := make([]int, 0, len(lines)+1)),
// lines comes from strings.SplitAfter on an already-resident Go string, so
// len(lines) <= len(text)+1 << math.MaxInt on 64-bit targets.
func TestChangedLinesPreservesLineBounds(t *testing.T) {
	t.Parallel()

	// Empty and identical inputs yield zero hunks.
	for _, pair := range [][2]string{{"", ""}, {"same\nline\n", "same\nline\n"}} {
		changes, err := ChangedLines(pair[0], pair[1])
		testutil.FailErr(t, "ChangedLines identical", err)
		if len(changes) != 0 {
			t.Fatalf("ChangedLines(%q, %q) = %+v, want empty", pair[0], pair[1], changes)
		}
	}

	// Positive control: multi-line edit produces exact 1-based hunk.
	changes, err := ChangedLines("a\nb\nc\n", "a\nB\nc\n")
	testutil.FailErr(t, "ChangedLines edit", err)
	if len(changes) != 1 || changes[0].StartLine != 2 || changes[0].EndLine != 2 || changes[0].Added != 1 || changes[0].Removed != 1 {
		t.Fatalf("ChangedLines(edit) = %+v, want single replacement at line 2", changes)
	}
}
