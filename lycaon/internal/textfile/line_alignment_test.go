package textfile

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
)

func randomLines(random *rand.Rand, count, kinds int) []string {
	lines := make([]string, count)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %d", random.Intn(kinds))
	}
	return lines
}

func editLines(random *rand.Rand, lines []string, edits, longest, kinds int) []string {
	out := slices.Clone(lines)
	for range edits {
		at := random.Intn(len(out) + 1)
		end := min(len(out), at+random.Intn(longest+1))
		out = slices.Replace(out, at, end, randomLines(random, random.Intn(longest+1), kinds)...)
	}
	return out
}

func TestAlignLinesPairsEveryLineThatCanStayInPlace(t *testing.T) {
	random := rand.New(rand.NewSource(1))
	check := func(before, after []string) {
		alignment := AlignLines(before, after)
		unresolved := func(gap LineGap) bool {
			return slices.ContainsFunc(alignment.Unresolved, func(other LineGap) bool { return other == gap })
		}
		found := 0
		gap := LineGap{}
		closeGap := func(beforeEnd, afterEnd int) {
			gap.BeforeEnd, gap.AfterEnd = beforeEnd, afterEnd
			if gap.BeforeEnd < gap.BeforeStart {
				t.Fatalf("pairs cross: before %q after %q alignment %+v", before, after, alignment)
			}
			if unresolved(gap) {
				found++
			} else if slices.ContainsFunc(before[gap.BeforeStart:gap.BeforeEnd], func(line string) bool {
				return slices.Contains(after[gap.AfterStart:gap.AfterEnd], line)
			}) {
				t.Fatalf("gap %+v leaves a shared line unpaired: before %q after %q", gap, before, after)
			}
			gap = LineGap{BeforeStart: beforeEnd + 1, AfterStart: afterEnd + 1}
		}
		for j, i := range alignment.Before {
			if i < 0 {
				continue
			}
			if before[i] != after[j] {
				t.Fatalf("line %d pairs %q with %q", j, after[j], before[i])
			}
			closeGap(i, j)
		}
		closeGap(len(before), len(after))
		if found != len(alignment.Unresolved) {
			t.Fatalf("%d of %d unresolved gaps hold a pair", len(alignment.Unresolved)-found, len(alignment.Unresolved))
		}
	}
	for _, kinds := range []int{1, 2, 5, 40, 100000} {
		for _, size := range []int{0, 1, 6, 30, 700} {
			for range 20 {
				before := randomLines(random, size, kinds)
				check(before, randomLines(random, random.Intn(size+1), kinds))
				check(before, editLines(random, before, 1+random.Intn(4), 1+size/10, kinds))
			}
		}
	}
}

func TestBothWaysToCompareAGapPairTheSameLines(t *testing.T) {
	random := rand.New(rand.NewSource(3))
	for range 5000 {
		kinds := 1 + random.Intn(12)
		before := randomLines(random, 1+random.Intn(60), kinds)
		after := editLines(random, before, 1+random.Intn(6), 6, kinds)
		gap := LineGap{BeforeEnd: len(before), AfterEnd: len(after)}
		table := lineAligner{before: before, after: after, out: LineAlignment{Before: make([]int, len(after))}}
		differences := lineAligner{before: before, after: after, out: LineAlignment{Before: make([]int, len(after))}}
		table.pairByTable(gap)
		if !differences.pairByDifferences(gap) || !slices.Equal(table.out.Before, differences.out.Before) {
			t.Fatalf("before %q after %q: table %v, differences %v", before, after, table.out.Before, differences.out.Before)
		}
	}
}

func TestAlignLinesWorkGrowsWithLinesAndDifferences(t *testing.T) {
	const count = 20000
	random := rand.New(rand.NewSource(2))
	distinct, repeated := randomLines(random, count, 1<<40), randomLines(random, count, 10)
	shuffled := slices.Clone(distinct)
	random.Shuffle(count, func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
	oneLine := slices.Clone(repeated)
	oneLine[0], oneLine[count-1] = "first", "last"
	for name, pair := range map[string][2][]string{
		"two changed lines around repeated ones": {repeated, oneLine},
		"many small edits":                       {distinct, editLines(random, distinct, count/50, 3, 10)},
		"nothing in common":                      {distinct, randomLines(random, count, 1<<40)},
		"the same ten lines in another order":    {repeated, randomLines(random, count, 10)},
		"every line moved":                       {distinct, shuffled},
	} {
		// The largest table costs a gap at most this much for each of its lines.
		limit := (len(pair[0]) + len(pair[1])) * 2 * maxGapDifferences
		if steps := AlignLines(pair[0], pair[1]).Steps; steps > limit {
			t.Errorf("%s: %d steps for %d lines, limit %d", name, steps, count, limit)
		}
	}
}
