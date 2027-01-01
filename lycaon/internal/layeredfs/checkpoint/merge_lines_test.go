package checkpoint

import (
	"bytes"
	"fmt"
	"math/rand"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
)

// mergeCase is a base with two edited versions, and what holds every edit once.
type mergeCase struct{ base, target, worker, both []string }

// repeatedLines is the number of different lines that a generated file repeats.
const repeatedLines = 3

// generateMerge edits parts of a file that untouched lines separate. Every edit
// belongs to one side, or with sharedEdits also to both. The answer is certain for
// every seed: a separator has more lines than there are repeated ones, so pairing
// repeated lines across it never pairs more, and an edit that both sides make has
// no repeated lines.
func generateMerge(random *rand.Rand, parts, longest int, sharedEdits bool) mergeCase {
	var c mergeCase
	next := 0
	lines := func(repeated bool) []string {
		out := make([]string, random.Intn(longest+1))
		for i := range out {
			next++
			out[i] = fmt.Sprintf("line %d\n", next)
			if repeated && random.Intn(2) == 0 {
				out[i] = fmt.Sprintf("repeated %d\n", random.Intn(repeatedLines))
			}
		}
		return out
	}
	for part := range parts {
		old, edited := lines(!sharedEdits), lines(!sharedEdits)
		target, worker, both := old, old, old
		sides := 3
		if sharedEdits {
			sides = 4
		}
		switch random.Intn(sides) {
		case 1:
			target, both = edited, edited
		case 2:
			worker, both = edited, edited
		case 3:
			target, worker, both = edited, edited, edited
		}
		var separator []string
		for line := range repeatedLines + 1 {
			separator = append(separator, fmt.Sprintf("untouched %d %d\n", part, line))
		}
		c.base = slices.Concat(c.base, old, separator)
		c.target = slices.Concat(c.target, target, separator)
		c.worker = slices.Concat(c.worker, worker, separator)
		c.both = slices.Concat(c.both, both, separator)
	}
	return c
}

func mergeLines(base, target, worker []string) (string, bool) {
	join := func(lines []string) []byte { return []byte(strings.Join(lines, "")) }
	merged, clean := ThreeWayMergeLines(join(base), join(target), join(worker))
	return string(merged), clean
}

func TestMergeHoldsEachSidesEditsOnce(t *testing.T) {
	random := rand.New(rand.NewSource(1))
	for _, longest := range []int{1, 4, 40, 600} {
		for _, sharedEdits := range []bool{false, true} {
			for range 40000 / (longest + 100) {
				c := generateMerge(random, 1+random.Intn(6), longest, sharedEdits)
				want := strings.Join(c.both, "")
				if merged, clean := mergeLines(c.base, c.target, c.worker); !clean || merged != want {
					t.Fatalf("clean %v\nbase %q\ntarget %q\nworker %q\nmerged %q\nwant %q", clean, c.base, c.target, c.worker, merged, want)
				}
			}
		}
	}
}

// Equal lines leave open which of them is new or gone. Both sides have to choose
// the same one, also when only one of them changed the line before.
func TestMergeHoldsAChangeOfRepeatedLinesOnceWhenBothSidesMakeIt(t *testing.T) {
	file := func(first string, repeated int) []string {
		return append(append([]string{first}, slices.Repeat([]string{"repeated\n"}, repeated)...), "last\n")
	}
	for before := 1; before <= 300; before += 1 + before/2 {
		for after := 1; after <= 300; after += 1 + after/2 {
			worker := file("changed\n", after)
			merged, clean := mergeLines(file("first\n", before), file("first\n", after), worker)
			if want := strings.Join(worker, ""); !clean || merged != want {
				t.Errorf("%d repeated lines become %d on both sides: clean %v, %d lines, want %d", before, after, clean, strings.Count(merged, "\n"), len(worker))
			}
		}
	}
}

// editWithoutACertainPlace changes the lines between "c" and "x". Lines before the
// edit stand in it again, so every line between the two can be one that it changed.
func editWithoutACertainPlace(random *rand.Rand) (base, edited []string) {
	repeated := func(count, period int) []string {
		lines := make([]string, count)
		for i := range lines {
			lines[i] = fmt.Sprintf("repeated %d\n", i%period)
		}
		return lines
	}
	period := 1 + random.Intn(3)
	base = repeated(1+random.Intn(8), period)
	if random.Intn(2) == 0 {
		// One period more is added or removed.
		edited = repeated(len(base)+period, period)
	} else {
		// A replacement holds the lines before it again, between others.
		before := repeated(period, period)
		base, edited = slices.Concat(before, []string{"old\n"}), slices.Clone(before)
		for _, line := range before {
			edited = append(edited, "new\n", line)
		}
		edited = append(edited, "new\n")
	}
	if random.Intn(2) == 0 {
		base, edited = edited, base
	}
	file := func(lines []string) []string {
		return slices.Concat([]string{"a\n", "b\n", "c\n"}, lines, []string{"x\n", "y\n", "z\n"})
	}
	return file(base), file(edited)
}

// A line that the other side adds or removes clear of all places of an edit
// merges, and one in or next to them is a conflict.
func TestMergeLeavesAnEditWithoutACertainPlaceToThePerson(t *testing.T) {
	random := rand.New(rand.NewSource(4))
	for range 20000 {
		base, target := editWithoutACertainPlace(random)
		first, end := 3, len(base)-3
		at := random.Intn(len(base))
		removed, added := 1, []string(nil)
		if random.Intn(2) == 0 {
			removed, added = 0, []string{"worker\n"}
		}
		worker := slices.Replace(slices.Clone(base), at, at+removed, added...)
		if slices.Equal(worker, target) {
			continue
		}
		apart := at+removed < first || at > end
		want := ""
		if apart {
			from := at
			if at > end {
				from += len(target) - len(base)
			}
			want = strings.Join(slices.Replace(slices.Clone(target), from, from+removed, added...), "")
		}
		if merged, clean := mergeLines(base, target, worker); clean != apart || merged != want {
			t.Fatalf("base %q target %q worker %q: %q %v, want %q %v", base, target, worker, merged, clean, want, apart)
		}
	}
}

func TestMergeDoesNotDependOnWhichSideIsWhich(t *testing.T) {
	random := rand.New(rand.NewSource(2))
	lines := func(length int) []string {
		out := make([]string, random.Intn(length+1))
		for i := range out {
			out[i] = fmt.Sprintf("%d\n", random.Intn(3))
		}
		return out
	}
	for range 20000 {
		base, target, worker := lines(6), lines(6), lines(6)
		merged, clean := mergeLines(base, target, worker)
		swapped, swappedClean := mergeLines(base, worker, target)
		if merged != swapped || clean != swappedClean {
			t.Fatalf("base %q target %q worker %q: %q %v, swapped %q %v", base, target, worker, merged, clean, swapped, swappedClean)
		}
		if merged, clean := mergeLines(base, base, worker); !clean || merged != strings.Join(worker, "") {
			t.Fatalf("base %q worker %q: an unchanged side gives %q %v", base, worker, merged, clean)
		}
	}
}

func TestMergeLeavesOverlappingEditsToThePerson(t *testing.T) {
	random := rand.New(rand.NewSource(3))
	for _, length := range []int{1, 30, 3000} {
		c := generateMerge(random, 5, 20, false)
		side := func(name string) []string {
			lines := make([]string, length)
			for i := range lines {
				lines[i] = fmt.Sprintf("%s %d\n", name, i)
			}
			return lines
		}
		place := func(lines, inserted []string) []string {
			at := slices.Index(lines, "untouched 2 0\n")
			return slices.Replace(slices.Clone(lines), at, at+1, inserted...)
		}
		if merged, clean := mergeLines(place(c.base, side("base")), place(c.target, side("target")), place(c.worker, side("worker"))); clean {
			t.Errorf("%d lines that both sides rewrote merge to %q", length, merged)
		}
	}
}

func TestMergeMemoryGrowsWithTheLines(t *testing.T) {
	allocated := func(count int) uint64 {
		base := make([]string, count)
		for i := range base {
			base[i] = fmt.Sprintf("line %d\n", i)
		}
		target, worker := slices.Clone(base), slices.Clone(base)
		target[count/4], worker[3*count/4] = "target\n", "worker\n"
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, clean := mergeLines(base, target, worker)
		runtime.ReadMemStats(&after)
		if !clean {
			t.Fatal("two separate edits conflict")
		}
		return after.TotalAlloc - before.TotalAlloc
	}
	// Four times the lines take four times the memory, and a table of them sixteen times.
	if small, large := allocated(1000), allocated(4000); large > 8*small {
		t.Fatalf("1000 lines take %d bytes and 4000 lines %d", small, large)
	}
}

func TestMergeLinesConflictSectionsAndRangeResolution(t *testing.T) {
	t.Run("conflict in line 2 of long file", func(t *testing.T) {
		var baseLines []string
		for i := 1; i <= 50; i++ {
			baseLines = append(baseLines, fmt.Sprintf("line %d\n", i))
		}
		targetLines := slices.Clone(baseLines)
		workerLines := slices.Clone(baseLines)
		targetLines[1] = "project 2\n"
		workerLines[1] = "worker 2\n"

		_, sections, clean := MergeLines([]byte(strings.Join(baseLines, "")), []byte(strings.Join(targetLines, "")), []byte(strings.Join(workerLines, "")))
		if clean {
			t.Fatal("expected conflict")
		}
		if len(sections) != 1 || sections[0].StartLine != 2 || sections[0].EndLine != 2 ||
			sections[0].Base != "line 2\n" || sections[0].Target != "project 2\n" || sections[0].Worker != "worker 2\n" {
			t.Fatalf("sections = %+v", sections)
		}
		resolved, _, ok, err := ResolveLineRanges(
			[]byte(strings.Join(baseLines, "")),
			[]byte(strings.Join(targetLines, "")),
			[]byte(strings.Join(workerLines, "")),
			[]LineRangeReplacement{{StartLine: 2, EndLine: 2, Content: "chosen 2"}},
		)
		if err != nil || !ok {
			t.Fatalf("ResolveLineRanges ok=%v err=%v", ok, err)
		}
		wantLines := slices.Clone(baseLines)
		wantLines[1] = "chosen 2\n"
		if string(resolved) != strings.Join(wantLines, "") {
			t.Fatalf("resolved mismatch")
		}
	})

	t.Run("two conflicts one settled stays open", func(t *testing.T) {
		base := []byte("a\nb\nc\nd\ne\n")
		target := []byte("a\nT2\nc\nT4\ne\n")
		worker := []byte("a\nW2\nc\nW4\ne\n")
		_, sections, clean := MergeLines(base, target, worker)
		if clean || len(sections) != 2 || sections[0].StartLine != 2 || sections[1].StartLine != 4 {
			t.Fatalf("clean=%v sections=%+v", clean, sections)
		}
		_, openSections, ok, err := ResolveLineRanges(base, target, worker, []LineRangeReplacement{{StartLine: 2, EndLine: 2, Content: "R2"}})
		if err != nil || ok || len(openSections) != 1 || openSections[0].StartLine != 4 {
			t.Fatalf("one settled: ok=%v err=%v openSections=%+v", ok, err, openSections)
		}
	})

	t.Run("conflict plus clean worker edit far away", func(t *testing.T) {
		base := []byte("1\n2\n3\n4\n5\n6\n")
		target := []byte("1\nT2\n3\n4\n5\n6\n")
		worker := []byte("1\nW2\n3\n4\n5\nW6\n")
		resolved, _, ok, err := ResolveLineRanges(base, target, worker, []LineRangeReplacement{{StartLine: 2, EndLine: 2, Content: "R2"}})
		if err != nil || !ok || string(resolved) != "1\nR2\n3\n4\n5\nW6\n" {
			t.Fatalf("resolved=%q ok=%v err=%v", resolved, ok, err)
		}
	})

	t.Run("insertion without project lines emits no section", func(t *testing.T) {
		base := []byte("a\nb\nc\n")
		target := []byte("a\nc\n")
		worker := []byte("a\nB\nc\n")
		_, sections, clean := MergeLines(base, target, worker)
		if clean {
			t.Fatal("expected conflict")
		}
		if len(sections) != 0 {
			t.Fatalf("expected no sections when target has no lines in collision, got %+v", sections)
		}
	})

	t.Run("CRLF and missing last line ending preserved", func(t *testing.T) {
		base := []byte("a\r\nb\r\nc")
		target := []byte("a\r\nT\r\nc")
		worker := []byte("a\r\nW\r\nc")
		resolved, _, ok, err := ResolveLineRanges(base, target, worker, []LineRangeReplacement{{StartLine: 2, EndLine: 2, Content: "R"}})
		if err != nil || !ok || string(resolved) != "a\r\nR\r\nc" {
			t.Fatalf("resolved=%q ok=%v err=%v", resolved, ok, err)
		}
		// Replacing last line without trailing newline keeps missing trailing newline.
		base2 := []byte("a\r\nb")
		target2 := []byte("a\r\nT")
		worker2 := []byte("a\r\nW")
		resolved2, _, ok2, err2 := ResolveLineRanges(base2, target2, worker2, []LineRangeReplacement{{StartLine: 2, EndLine: 2, Content: "R"}})
		if err2 != nil || !ok2 || string(resolved2) != "a\r\nR" {
			t.Fatalf("resolved2=%q ok=%v err=%v", resolved2, ok2, err2)
		}
	})

	t.Run("range over clean worker edit supersedes it", func(t *testing.T) {
		base := []byte("1\n2\n3\n4\n5\n")
		target := []byte("1\nT2\n3\n4\n5\n")
		worker := []byte("1\nW2\n3\nW4\n5\n")
		resolved, _, ok, err := ResolveLineRanges(base, target, worker, []LineRangeReplacement{
			{StartLine: 2, EndLine: 2, Content: "R2"},
			{StartLine: 4, EndLine: 4, Content: "R4"},
		})
		if err != nil || !ok || string(resolved) != "1\nR2\n3\nR4\n5\n" {
			t.Fatalf("resolved=%q ok=%v err=%v", resolved, ok, err)
		}
	})

	t.Run("stated range smaller than shown conflict", func(t *testing.T) {
		base := []byte("1\n2\n3\n4\n")
		target := []byte("1\nT2\nT3\n4\n")
		worker := []byte("1\nW2\nW3\n4\n")
		resolved, _, ok, err := ResolveLineRanges(base, target, worker, []LineRangeReplacement{
			{StartLine: 2, EndLine: 2, Content: "R2"},
		})
		if err != nil || !ok || string(resolved) != "1\nR2\nT3\n4\n" {
			t.Fatalf("resolved=%q ok=%v err=%v", resolved, ok, err)
		}
	})
}

func TestResolveLineRangesOpenSectionAfterWorkerDeletionAndInsertion(t *testing.T) {
	t.Run("worker_deletion_in_first_section", func(t *testing.T) {
		base := []byte("A\nB\nC\nD\nE\n")
		target := []byte("X\nY\nZ\nD\nP\n")
		worker := []byte("D\nW\n")
		_, sections, clean, err := ResolveLineRanges(base, target, worker, []LineRangeReplacement{
			{StartLine: 1, EndLine: 3, Content: "X\nY\nZ\n"},
		})
		if err != nil {
			t.Fatalf("ResolveLineRanges err = %v", err)
		}
		if clean {
			t.Fatal("expected second conflict to stay open")
		}
		if len(sections) != 1 {
			t.Fatalf("sections = %+v, want 1 open section", sections)
		}
		got := sections[0]
		want := ConflictSection{StartLine: 5, EndLine: 5, Base: "E\n", Target: "P\n", Worker: "W\n"}
		if got != want {
			t.Fatalf("section = %+v, want %+v", got, want)
		}
	})

	t.Run("worker_insertion_in_first_section", func(t *testing.T) {
		base := []byte("A\nB\nC\n")
		target := []byte("A\nP1\nB\nP2\n")
		worker := []byte("A\nW1\nW2\nB\nW3\n")
		_, sections, clean, err := ResolveLineRanges(base, target, worker, []LineRangeReplacement{
			{StartLine: 2, EndLine: 2, Content: "R1\n"},
		})
		if err != nil {
			t.Fatalf("ResolveLineRanges err = %v", err)
		}
		if clean {
			t.Fatal("expected second conflict to stay open")
		}
		if len(sections) != 1 {
			t.Fatalf("sections = %+v, want 1 open section", sections)
		}
		got := sections[0]
		want := ConflictSection{StartLine: 4, EndLine: 4, Base: "C\n", Target: "P2\n", Worker: "W3\n"}
		if got != want {
			t.Fatalf("section = %+v, want %+v", got, want)
		}
	})
}

// A file that is not text has no lines to join, so two different changes of it
// conflict even where they are far apart.
func TestTwoChangesOfABinaryFileConflict(t *testing.T) {
	base := []byte("\x00head\nmiddle\nlast\n")
	target, worker := []byte("\x00HEAD\nmiddle\nlast\n"), []byte("\x00head\nmiddle\nLAST\n")
	if merged, clean := ThreeWayMergeLines(base, target, worker); clean {
		t.Fatalf("joined two binary versions to %q", merged)
	}
	for _, sides := range [][3][]byte{{base, base, worker}, {base, worker, base}, {base, worker, worker}} {
		if merged, clean := ThreeWayMergeLines(sides[0], sides[1], sides[2]); !clean || string(merged) != string(worker) {
			t.Fatalf("one change gives %q (clean %v), want the changed version", merged, clean)
		}
	}
}

// Two changes are joined in the text, not in the bytes that hold it.
func TestMergeLinesJoinsTextOfEveryEncoding(t *testing.T) {
	const base, target, worker, joined = "a\nb\nc\nd\n", "A\nb\nc\nd\n", "a\nb\nc\n\u010a\n", "A\nb\nc\n\u010a\n"
	for _, encoding := range []string{textfile.UTF8, textfile.UTF8BOM, textfile.UTF16LEBOM, textfile.UTF16BEBOM} {
		in := func(text string) []byte { return testutil.EncodeTextFixture(t, text, encoding) }
		merged, _, clean := MergeLines(in(base), in(target), in(worker))
		if !clean || !bytes.Equal(merged, in(joined)) {
			t.Errorf("%s: %x (clean %v), want %x", encoding, merged, clean, in(joined))
		}
	}
	unknown := func(text string) []byte { return append([]byte("caf\xe9\n"), text...) }
	if merged, _, clean := MergeLines(unknown(base), unknown(target), unknown(worker)); clean {
		t.Errorf("joined text of an unknown encoding to %q", merged)
	}
}
