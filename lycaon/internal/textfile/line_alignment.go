package textfile

// maxTableCells bounds the table that finds the longest common subsequence of
// one gap. A larger gap is compared by its differences.
const maxTableCells = 65536

// maxGapDifferences bounds the removed and added lines looked for in a gap that
// is too large for the table.
const maxGapDifferences = 128

// LineAlignment pairs the unchanged lines of two versions of a text, in order.
type LineAlignment struct {
	// Before holds for each line of the later version the index of the same line
	// in the earlier version, or -1.
	Before []int
	// Unresolved lists the gaps that differ too much to compare. Their lines are
	// unpaired, also where both versions hold the same line.
	Unresolved []LineGap
	// Steps counts the line visits and table cells that the comparison took.
	Steps int
}

// LineGap is a range of lines in the earlier and in the later version.
type LineGap struct {
	BeforeStart, BeforeEnd int
	AfterStart, AfterEnd   int
}

// AlignLines compares two versions of a text. It pairs the common ends and as
// many lines between them as possible. When the middle is large and differs too
// much for that, it is divided at lines that both versions hold once. Memory
// grows with the lines, and time with the lines and the differences.
func AlignLines(before, after []string) LineAlignment {
	a := lineAligner{before: before, after: after}
	a.out.Before = make([]int, len(after))
	for i := range a.out.Before {
		a.out.Before[i] = -1
	}
	middle := a.pairEnds(LineGap{BeforeEnd: len(before), AfterEnd: len(after)})
	if a.pairMost(middle) {
		return a.out
	}
	for _, gap := range a.pairLinesHeldOnce(middle) {
		if gap = a.pairEnds(gap); !a.pairMost(gap) {
			a.out.Unresolved = append(a.out.Unresolved, gap)
		}
	}
	return a.out
}

type lineAligner struct {
	before, after []string
	out           LineAlignment
	table         []int32
}

func (g LineGap) sizes() (before, after int) {
	return g.BeforeEnd - g.BeforeStart, g.AfterEnd - g.AfterStart
}

// pairEnds pairs the equal lines at both ends of a gap and returns the rest.
func (a *lineAligner) pairEnds(gap LineGap) LineGap {
	for gap.BeforeStart < gap.BeforeEnd && gap.AfterStart < gap.AfterEnd && a.before[gap.BeforeStart] == a.after[gap.AfterStart] {
		a.out.Before[gap.AfterStart] = gap.BeforeStart
		gap.BeforeStart++
		gap.AfterStart++
		a.out.Steps++
	}
	for gap.BeforeStart < gap.BeforeEnd && gap.AfterStart < gap.AfterEnd && a.before[gap.BeforeEnd-1] == a.after[gap.AfterEnd-1] {
		gap.BeforeEnd--
		gap.AfterEnd--
		a.out.Before[gap.AfterEnd] = gap.BeforeEnd
		a.out.Steps++
	}
	return gap
}

// pairLinesHeldOnce pairs the longest series of lines in a gap that both versions
// hold exactly once and in the same order. It returns the gaps in between. Lines
// outside the gap count too, or where the common ends stop would decide which
// lines pair, and the same change could be placed differently in two versions.
func (a *lineAligner) pairLinesHeldOnce(within LineGap) []LineGap {
	type place struct{ inBefore, inAfter, before int }
	beforeLines, _ := within.sizes()
	places := make(map[string]place, beforeLines)
	for i := within.BeforeStart; i < within.BeforeEnd; i++ {
		places[a.before[i]] = place{inBefore: places[a.before[i]].inBefore + 1, before: i}
		a.out.Steps++
	}
	for _, end := range [][]string{a.before[:within.BeforeStart], a.before[within.BeforeEnd:]} {
		for _, line := range end {
			if _, ok := places[line]; ok {
				places[line] = place{inBefore: 2}
			}
			a.out.Steps++
		}
	}
	for j := within.AfterStart; j < within.AfterEnd; j++ {
		if held, ok := places[a.after[j]]; ok {
			held.inAfter++
			places[a.after[j]] = held
		}
		a.out.Steps++
	}

	// ends[n] is the line that ends a series of n+1 lines earliest in before.
	type sharedLine struct{ before, after, previous int }
	var shared []sharedLine
	var ends []int
	for j := within.AfterStart; j < within.AfterEnd; j++ {
		held := places[a.after[j]]
		a.out.Steps++
		if held.inBefore != 1 || held.inAfter != 1 {
			continue
		}
		low, high := 0, len(ends)
		for low < high {
			middle := low + (high-low)/2
			a.out.Steps++
			if shared[ends[middle]].before < held.before {
				low = middle + 1
			} else {
				high = middle
			}
		}
		line := sharedLine{before: held.before, after: j, previous: -1}
		if low > 0 {
			line.previous = ends[low-1]
		}
		if low == len(ends) {
			ends = append(ends, len(shared))
		} else {
			ends[low] = len(shared)
		}
		shared = append(shared, line)
	}

	gaps := make([]LineGap, len(ends)+1)
	last := -1
	if len(ends) > 0 {
		last = ends[len(ends)-1]
	}
	rest := within
	for n := len(ends); n > 0; n-- {
		line := shared[last]
		a.out.Before[line.after] = line.before
		gaps[n] = rest
		gaps[n].BeforeStart, gaps[n].AfterStart = line.before+1, line.after+1
		rest.BeforeEnd, rest.AfterEnd, last = line.before, line.after, line.previous
	}
	gaps[0] = rest
	return gaps
}

// pairMost pairs as many lines of a gap as can be paired in order. It pairs
// nothing and returns false when the gap is large and differs too much.
func (a *lineAligner) pairMost(gap LineGap) bool {
	before, after := gap.sizes()
	if before == 0 || after == 0 {
		return true
	}
	if int64(before)*int64(after) <= maxTableCells {
		a.pairByTable(gap)
		return true
	}
	return a.pairByDifferences(gap)
}

// pairByTable pairs a longest common subsequence of a small gap.
func (a *lineAligner) pairByTable(gap LineGap) {
	before, after := gap.sizes()
	columns := after + 1
	if cells := (before + 1) * columns; cap(a.table) < cells {
		a.table = make([]int32, cells)
	} else {
		a.table = a.table[:cells]
		clear(a.table)
	}
	for i := before - 1; i >= 0; i-- {
		for j := after - 1; j >= 0; j-- {
			a.out.Steps++
			if a.before[gap.BeforeStart+i] == a.after[gap.AfterStart+j] {
				a.table[i*columns+j] = a.table[(i+1)*columns+j+1] + 1
			} else {
				a.table[i*columns+j] = max(a.table[(i+1)*columns+j], a.table[i*columns+j+1])
			}
		}
	}
	for i, j := 0, 0; i < before && j < after; {
		a.out.Steps++
		switch {
		case a.before[gap.BeforeStart+i] == a.after[gap.AfterStart+j]:
			a.out.Before[gap.AfterStart+j] = gap.BeforeStart + i
			i++
			j++
		case a.table[(i+1)*columns+j] >= a.table[i*columns+j+1]:
			i++
		default:
			j++
		}
	}
}

// pairByDifferences pairs the same lines as pairByTable with Myers' greedy
// comparison, from the end of the gap to its start. It pairs nothing and returns
// false above maxGapDifferences.
func (a *lineAligner) pairByDifferences(gap LineGap) bool {
	before, after := gap.sizes()
	// reach[d][(d+k)/2] is the most lines from the end of before that d
	// differences cover while they cover k fewer lines of after.
	var reach [][]int32
	for d := 0; d <= maxGapDifferences; d++ {
		row := make([]int32, d+1)
		reach = append(reach, row)
		for k := -d; k <= d; k += 2 {
			x := 0
			if d > 0 {
				x = furthest(reach[d-1], d, k)
			}
			y := x - k
			a.out.Steps++
			for x < before && y < after && a.before[gap.BeforeEnd-1-x] == a.after[gap.AfterEnd-1-y] {
				x++
				y++
				a.out.Steps++
			}
			row[(d+k)/2] = int32(x) // #nosec G115 -- a line index of a text in memory
			if x == before && y == after {
				a.pairPath(gap, reach)
				return true
			}
		}
	}
	return false
}

// furthest continues to diagonal k with difference d from the row before it.
func furthest(previous []int32, d, k int) int {
	at := (d + k) / 2 // the row before has diagonal k-1 at at-1 and k+1 at at
	if k == -d || k != d && previous[at-1] < previous[at] {
		return int(previous[at])
	}
	return int(previous[at-1]) + 1
}

// pairPath walks from the start of a gap. Between equally short ways it removes
// a line before it adds one, as pairByTable does.
func (a *lineAligner) pairPath(gap LineGap, reach [][]int32) {
	x, y := gap.sizes()
	for d := len(reach) - 1; x > 0 && y > 0; {
		a.out.Steps++
		if a.before[gap.BeforeEnd-x] == a.after[gap.AfterEnd-y] {
			a.out.Before[gap.AfterEnd-y] = gap.BeforeEnd - x
			x--
			y--
			continue
		}
		d--
		if k := x - 1 - y; -d <= k && k <= d && int(reach[d][(d+k)/2]) >= x-1 {
			x--
		} else {
			y--
		}
	}
}
