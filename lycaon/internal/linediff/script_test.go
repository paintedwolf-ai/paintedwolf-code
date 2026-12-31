package linediff

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
)

// TestDiffScriptComparesTransformedLinesAndBoundsItsStorage covers the shared
// engine both diff presentations use.
func TestDiffScriptComparesTransformedLinesAndBoundsItsStorage(t *testing.T) {
	oldLines, newLines := []string{"a", "b", "c", "d"}, []string{"a", "B", "c", "d", "e"}
	ops, err := Script(oldLines, newLines, nil, 0)
	testutil.FailErr(t, "compute bounded diff script", err)
	var tags strings.Builder
	for _, op := range ops {
		tags.WriteByte(op.Tag)
	}
	if tags.String() != " -+  +" {
		t.Fatalf("script = %q %+v", tags.String(), ops)
	}
	fold := strings.EqualFold
	folded, err := Script(oldLines, newLines, fold, 0)
	if err != nil || len(folded) != 5 || folded[1].Tag != ' ' || folded[1].Old != 1 || folded[1].New != 1 {
		t.Fatalf("folded = %+v %v", folded, err)
	}
	// Unchanged edges do not enter the edit frontier, but the output script still owns capacity.
	if _, err := Script([]string{"x", "1", "y"}, []string{"x", "2", "y"}, nil, 81); err != nil {
		t.Fatalf("trimmed comparison refused at exact limit: %v", err)
	}
	if _, err := Script([]string{"x", "1", "y"}, []string{"x", "2", "y"}, nil, 80); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("trimmed comparison one cell below limit = %v, want ErrTooLarge", err)
	}
	if _, err := Script([]string{"1", "2", "3"}, []string{"4", "5", "6"}, nil, 169); err != nil {
		t.Fatalf("full edit refused at exact limit: %v", err)
	}
	if _, err := Script([]string{"1", "2", "3"}, []string{"4", "5", "6"}, nil, 168); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("full edit one cell below limit = %v, want ErrTooLarge", err)
	}
	hunks := Hunks(ops, 0, func(i int) bool { return ops[i].Tag != ' ' && i != 5 })
	if len(hunks) != 1 || hunks[0].OldStart != 2 || hunks[0].OldCount != 1 || hunks[0].NewCount != 1 {
		t.Fatalf("hunks without the ignored addition = %+v", hunks)
	}
	far := Hunks(ops, 1, nil)
	if len(far) != 1 || far[0].StartOp != 0 || far[0].EndOp != 6 {
		t.Fatalf("merged hunks = %+v", far)
	}
}

func TestDiffScriptScatteredChangesInFiftyThousandLinesStayBounded(t *testing.T) {
	oldLines := make([]string, 50000)
	newLines := make([]string, len(oldLines))
	for i := range oldLines {
		oldLines[i] = fmt.Sprintf("line %05d\n", i)
		newLines[i] = oldLines[i]
	}
	for i := 0; i < 100; i++ {
		newLines[i*500+10] = fmt.Sprintf("changed %d\n", i)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	ops, err := Script(oldLines, newLines, nil, 8<<20)
	runtime.ReadMemStats(&after)
	testutil.FailErr(t, "compare scattered edits", err)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 12<<20 {
		t.Fatalf("comparison allocated %d bytes", allocated)
	}
	var old, new []string
	changes := 0
	for _, op := range ops {
		switch op.Tag {
		case ' ':
			if oldLines[op.Old] != newLines[op.New] {
				t.Fatal("unchanged operation changed a line")
			}
			old = append(old, oldLines[op.Old])
			new = append(new, newLines[op.New])
		case '-':
			old = append(old, oldLines[op.Old])
			changes++
		case '+':
			new = append(new, newLines[op.New])
			changes++
		default:
			t.Fatalf("unknown operation %q", op.Tag)
		}
	}
	if strings.Join(old, "") != strings.Join(oldLines, "") || strings.Join(new, "") != strings.Join(newLines, "") || changes != 200 {
		t.Fatalf("script lost input or edit count: old=%d new=%d changes=%d", len(old), len(new), changes)
	}
	if hunks := Hunks(ops, 3, nil); len(hunks) != 100 {
		t.Fatalf("hunks=%d", len(hunks))
	}
}

func TestUnifiedDiffWithinStopsAtItsCeiling(t *testing.T) {
	if _, err := UnifiedWithin("from", "to", "1\n2\n3\n", "4\n5\n6\n", 3, 201); err != nil {
		t.Fatalf("err at exact edit ceiling = %v, want nil", err)
	}
	if _, err := UnifiedWithin("from", "to", "1\n2\n3\n", "4\n5\n6\n", 3, 200); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err one cell below edit ceiling = %v, want ErrTooLarge", err)
	}
	if _, err := UnifiedWithin("from", "to", "1\n2\n", "1\n2\n3\n", 3, 70); err != nil {
		t.Fatalf("err at exact table ceiling = %v, want nil", err)
	}
	if _, err := UnifiedWithin("from", "to", "1\n2\n", "1\n2\n3\n", 3, 69); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err one cell below table ceiling = %v, want ErrTooLarge", err)
	}
	// Splitting these into lines would itself exceed the ceiling.
	newlines := strings.Repeat("\n", 2<<20)
	other := "x" + newlines
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := UnifiedWithin("from", "to", newlines, other, 3, 1<<20)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want the line tables over the ceiling", err)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("refusal allocated %d bytes", allocated)
	}
}

func TestUnifiedDiffWithinNeedsNoSearchWhenOneSideOnlyGrew(t *testing.T) {
	var grown strings.Builder
	grown.WriteString("head\n")
	for i := range 20_000 {
		fmt.Fprintf(&grown, "added %d\n", i)
	}
	grown.WriteString("tail\n")
	cells := int64(20_006 * 10)
	got, err := UnifiedWithin("from", "to", "head\ntail\n", grown.String(), 3, cells)
	testutil.FailErr(t, "growth", err)
	if strings.Count(got, "\n+ ") != 20_000 || strings.Contains(got, "\n- ") {
		t.Fatalf("diff has %d added lines", strings.Count(got, "\n+ "))
	}
	shrunk, err := UnifiedWithin("from", "to", grown.String(), "head\ntail\n", 3, cells)
	testutil.FailErr(t, "shrinkage", err)
	if strings.Count(shrunk, "\n- ") != 20_000 || strings.Contains(shrunk, "\n+ ") {
		t.Fatalf("diff has %d removed lines", strings.Count(shrunk, "\n- "))
	}
}

func TestUnifiedDiffWithinRendersHunks(t *testing.T) {
	for _, c := range []struct{ from, to, want string }{
		{"", "", ""},
		{"", "\n", "--- from\n+++ to\n@@ -1,0 +1,1 @@\n+ \n"},
		{"\n", "", "--- from\n+++ to\n@@ -1,1 +1,0 @@\n- \n"},
		{"", "a\nb\n", "--- from\n+++ to\n@@ -1,0 +1,2 @@\n+ a\n+ b\n"},
		{"a\nb\n", "", "--- from\n+++ to\n@@ -1,2 +1,0 @@\n- a\n- b\n"},
		{"a\nb\n", "a\nb\n", ""},
		{"a\nc\n", "a\nb\nc\n", "--- from\n+++ to\n@@ -1,2 +1,3 @@\n  a\n+ b\n  c\n"},
		{"a\nb\nc\n", "a\nc\n", "--- from\n+++ to\n@@ -1,3 +1,2 @@\n  a\n- b\n  c\n"},
		{"a\nb\nc\n", "x\nb\ny\n", "--- from\n+++ to\n@@ -1,3 +1,3 @@\n- a\n+ x\n  b\n- c\n+ y\n"},
		{"1\n2\n3\n4\n5\n6\n7\n8\n9\n", "1\nx\n3\n4\n5\n6\n7\ny\n9\n", "--- from\n+++ to\n@@ -1,9 +1,9 @@\n  1\n- 2\n+ x\n  3\n  4\n  5\n  6\n  7\n- 8\n+ y\n  9\n"},
		{
			"1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\n13\n14\n",
			"1\na\nb\n3\n4\n5\n6\n7\n8\n9\n10\n13\n14\n",
			"--- from\n+++ to\n@@ -1,5 +1,6 @@\n  1\n- 2\n+ a\n+ b\n  3\n  4\n  5\n@@ -8,7 +9,5 @@\n  8\n  9\n  10\n- 11\n- 12\n  13\n  14\n",
		},
		{"same\n", "same\n\n", "--- from\n+++ to\n@@ -1,1 +1,2 @@\n  same\n+ \n"},
		{"\n", "", ""},
		{"", "\n", ""},
		{"\n", "\n\n", "--- from\n+++ to\n@@ -1,1 +1,2 @@\n  \n+ \n"},
		{"\n\n", "\n", "--- from\n+++ to\n@@ -1,2 +1,1 @@\n  \n- \n"},
	} {
		got, err := UnifiedWithin("from", "to", c.from, c.to, 3, 1<<20)
		testutil.FailErr(t, "bounded diff", err)
		if got != c.want {
			t.Fatalf("%q to %q = %q, want %q", c.from, c.to, got, c.want)
		}
	}

	// Verify exact Hunks coordinates when two far-apart hunks have different sizes.
	oldLines := textfile.SplitLines("1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\n13\n14\n")
	newLines := textfile.SplitLines("1\na\nb\n3\n4\n5\n6\n7\n8\n9\n10\n13\n14\n")
	ops, err := Script(oldLines, newLines, nil, 0)
	testutil.FailErr(t, "script two hunks", err)
	hunks := Hunks(ops, 3, nil)
	wantHunks := []Hunk{
		{OldStart: 1, OldCount: 5, NewStart: 1, NewCount: 6, StartOp: 0, EndOp: 7},
		{OldStart: 8, OldCount: 7, NewStart: 9, NewCount: 5, StartOp: 9, EndOp: 16},
	}
	if len(hunks) != len(wantHunks) || hunks[0] != wantHunks[0] || hunks[1] != wantHunks[1] {
		t.Fatalf("two-hunk positions = %+v, want %+v", hunks, wantHunks)
	}
}
