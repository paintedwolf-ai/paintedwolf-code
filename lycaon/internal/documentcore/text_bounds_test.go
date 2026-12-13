package documentcore

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestChangedLinesBoundsAndPositiveDiff(t *testing.T) {
	t.Parallel()

	// Negative: identical / empty inputs produce zero hunks cleanly.
	changes, err := ChangedLines("", "")
	testutil.FailErr(t, "empty ChangedLines", err)
	if len(changes) != 0 {
		t.Fatalf("ChangedLines(empty) = %+v, want empty", changes)
	}

	// Negative: lineSymbol rejects indices beyond Unicode scalar capacity (preventing rune overflow in ChangedLines).
	if _, ok := lineSymbol(0x110000); ok {
		t.Fatal("lineSymbol(0x110000) returned ok=true, want false")
	}

	// Positive control: ordinary multi-line edit produces exact 1-based hunk.
	changes, err = ChangedLines("a\nb\nc\n", "a\nB\nc\n")
	testutil.FailErr(t, "ChangedLines edit", err)
	if len(changes) != 1 || changes[0].StartLine != 2 || changes[0].EndLine != 2 || changes[0].Added != 1 || changes[0].Removed != 1 {
		t.Fatalf("ChangedLines(edit) = %+v, want single replacement at line 2", changes)
	}
}
