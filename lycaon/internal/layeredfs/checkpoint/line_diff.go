package checkpoint

import (
	"slices"
	"strings"
)

// maxAlignedCells bounds the exact comparison of two ranges of lines. Larger
// ranges are first divided at lines that both hold once.
const maxAlignedCells = 1 << 22

// lineEdit replaces the lines from startIdx to endIdx.
type lineEdit struct {
	startIdx, endIdx int
	repl             []string
}

// LineChange is one place where two texts differ. Lines keep their endings.
type LineChange struct{ Removed, Added []string }

// LineChanges lists where two texts differ, as merging them sees it.
func LineChanges(before, after string) []LineChange {
	old := splitLinesKeepTerm(before)
	edits := diffLines(old, splitLinesKeepTerm(after))
	out := make([]LineChange, len(edits))
	for i, edit := range edits {
		out[i] = LineChange{Removed: old[edit.startIdx:edit.endIdx], Added: edit.repl}
	}
	return out
}

func diffLines(base, mod []string) []lineEdit {
	d := lineDiff{base: base, mod: mod}
	d.compare(0, len(base), 0, len(mod))
	return d.edits
}

type lineDiff struct {
	base, mod []string
	edits     []lineEdit
}

func (d *lineDiff) compare(bStart, bEnd, mStart, mEnd int) {
	for bStart < bEnd && mStart < mEnd && d.base[bStart] == d.mod[mStart] {
		bStart++
		mStart++
	}
	for bEnd > bStart && mEnd > mStart && d.base[bEnd-1] == d.mod[mEnd-1] {
		bEnd--
		mEnd--
	}
	if bStart == bEnd && mStart == mEnd {
		return
	}
	var shared [][2]int
	exact := (bEnd-bStart)*(mEnd-mStart) <= maxAlignedCells
	if exact {
		shared = d.align(bStart, bEnd, mStart, mEnd)
	} else {
		shared = d.anchors(bStart, bEnd, mStart, mEnd)
	}
	if len(shared) == 0 {
		d.edits = append(d.edits, lineEdit{startIdx: bStart, endIdx: bEnd, repl: d.mod[mStart:mEnd]})
		return
	}
	for _, at := range append(shared, [2]int{bEnd, mEnd}) {
		if exact && (at[0] > bStart || at[1] > mStart) {
			d.edits = append(d.edits, lineEdit{startIdx: bStart, endIdx: at[0], repl: d.mod[mStart:at[1]]})
		} else if !exact {
			d.compare(bStart, at[0], mStart, at[1])
		}
		bStart, mStart = at[0]+1, at[1]+1
	}
}

// align finds a longest common subsequence of two ranges, as pairs of indexes.
func (d *lineDiff) align(bStart, bEnd, mStart, mEnd int) [][2]int {
	n, m := bEnd-bStart, mEnd-mStart
	width := m + 1
	common := make([]int32, (n+1)*width)
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if d.base[bStart+i] == d.mod[mStart+j] {
				common[i*width+j] = 1 + common[(i+1)*width+j+1]
			} else {
				common[i*width+j] = max(common[(i+1)*width+j], common[i*width+j+1])
			}
		}
	}
	var out [][2]int
	for i, j := 0, 0; i < n && j < m; {
		switch {
		case d.base[bStart+i] == d.mod[mStart+j]:
			out = append(out, [2]int{bStart + i, mStart + j})
			i++
			j++
		case common[(i+1)*width+j] >= common[i*width+j+1]:
			i++
		default:
			j++
		}
	}
	return out
}

// anchors finds the longest run of lines in the same order that each range holds once.
func (d *lineDiff) anchors(bStart, bEnd, mStart, mEnd int) [][2]int {
	type place struct{ inBase, inMod, at int }
	places := make(map[string]*place, bEnd-bStart)
	for i := bStart; i < bEnd; i++ {
		if p := places[d.base[i]]; p != nil {
			p.inBase++
		} else {
			places[d.base[i]] = &place{inBase: 1, at: i}
		}
	}
	for j := mStart; j < mEnd; j++ {
		if p := places[d.mod[j]]; p != nil {
			p.inMod++
		}
	}
	type link struct {
		pair [2]int
		prev int
	}
	var links []link
	var tails []int
	for j := mStart; j < mEnd; j++ {
		p := places[d.mod[j]]
		if p == nil || p.inBase != 1 || p.inMod != 1 {
			continue
		}
		at, _ := slices.BinarySearchFunc(tails, p.at, func(tail, want int) int { return links[tail].pair[0] - want })
		prev := -1
		if at > 0 {
			prev = tails[at-1]
		}
		links = append(links, link{pair: [2]int{p.at, j}, prev: prev})
		if at == len(tails) {
			tails = append(tails, len(links)-1)
		} else {
			tails[at] = len(links) - 1
		}
	}
	if len(tails) == 0 {
		return nil
	}
	out := make([][2]int, len(tails))
	for i, at := len(tails)-1, tails[len(tails)-1]; i >= 0; i, at = i-1, links[at].prev {
		out[i] = links[at].pair
	}
	return out
}

// spanOf is the range of base lines that some edits cover.
func spanOf(groups ...[]lineEdit) (start, end int) {
	start = -1
	for _, edits := range groups {
		for _, edit := range edits {
			if start < 0 || edit.startIdx < start {
				start = edit.startIdx
			}
			end = max(end, edit.endIdx)
		}
	}
	return start, end
}

// editedLines is base[start:end] with the edits that lie within it applied.
func editedLines(base []string, edits []lineEdit, start, end int) []string {
	var out []string
	at := start
	for _, edit := range edits {
		if edit.startIdx < start || edit.endIdx > end {
			continue
		}
		out = append(append(out, base[at:edit.startIdx]...), edit.repl...)
		at = edit.endIdx
	}
	return append(out, base[at:end]...)
}

func editsOverlap(a, b lineEdit) bool {
	if a.startIdx == a.endIdx || b.startIdx == b.endIdx {
		// An insertion touches a range at either end of it.
		return a.startIdx <= b.endIdx && b.startIdx <= a.endIdx
	}
	return a.startIdx < b.endIdx && b.startIdx < a.endIdx
}

func splitLinesKeepTerm(s string) []string {
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
