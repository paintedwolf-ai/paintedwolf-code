package checkpoint

import (
	"fmt"
	"math/rand"
	"runtime"
	"slices"
	"strings"
	"testing"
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
	file := func(lines []string) FileVersion { return held(strings.Join(lines, "")) }
	merge := MergeFile(file(base), file(target), file(worker))
	return string(merge.Result.Body), merge.Conflict == ""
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
