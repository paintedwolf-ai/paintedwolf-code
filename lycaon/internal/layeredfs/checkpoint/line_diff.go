package checkpoint

import (
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/textfile"
)

// lineEdit replaces the base lines from startIdx to endIdx. When lines before it
// also stand in it, either ones can count as unchanged and the edit can start
// earlier too. The first line it can start at is earliest.
type lineEdit struct {
	startIdx int
	endIdx   int
	repl     []string
	earliest int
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

// diffLines lists the edits that turn base into mod, in order and with an
// unchanged line between any two. A part that differs too much to compare is
// one edit, so another change inside it is a conflict. Of equal lines the first
// one counts as unchanged, so that both sides of a merge put the same insertion
// or removal in the same place.
func diffLines(base, mod []string) []lineEdit {
	var edits []lineEdit
	basePos, modPos, previousEnd := 0, 0, 0
	editUpTo := func(baseEnd, modEnd int) {
		if basePos < baseEnd || modPos < modEnd {
			edit := lineEdit{startIdx: basePos, endIdx: baseEnd, repl: mod[modPos:modEnd]}
			edit.earliest = earliestStart(base, previousEnd, edit)
			edits = append(edits, edit)
			previousEnd = baseEnd
		}
		basePos, modPos = baseEnd+1, modEnd+1
	}
	for j, i := range textfile.AlignLines(base, mod).Before {
		if i < 0 {
			continue
		}
		if at := slices.Index(mod[modPos:j], base[i]); at >= 0 {
			j = modPos + at
		} else if at := slices.Index(base[basePos:i], base[i]); at >= 0 {
			i = basePos + at
		}
		editUpTo(i, j)
	}
	editUpTo(len(base), len(mod))
	return edits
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
	for _, edit := range edits[sort.Search(len(edits), func(i int) bool { return edits[i].startIdx >= start }):] {
		if edit.endIdx > end {
			break
		}
		out = append(append(out, base[at:edit.startIdx]...), edit.repl...)
		at = edit.endIdx
	}
	return append(out, base[at:end]...)
}

// wholeEdits widens a range of base lines so that it cuts none of the edits in two.
func wholeEdits(edits []lineEdit, from, to int) (int, int) {
	first := sort.Search(len(edits), func(i int) bool { return edits[i].endIdx > from })
	last := sort.Search(len(edits), func(i int) bool { return edits[i].startIdx >= to }) - 1
	if first <= last {
		return min(from, edits[first].startIdx), max(to, edits[last].endIdx)
	}
	return from, to
}

// earliestStart looks for the unchanged lines before an edit among the lines that
// it removes and among those that it adds, but not beyond the edit before it.
func earliestStart(base []string, previousEnd int, edit lineEdit) int {
	unchanged := base[previousEnd:edit.startIdx]
	return edit.startIdx - max(linesFoundAgain(unchanged, base[edit.startIdx:edit.endIdx]), linesFoundAgain(unchanged, edit.repl))
}

// linesFoundAgain counts how many of the last unchanged lines stand in the same
// order further on, in the text of the unchanged and then the changed lines.
func linesFoundAgain(unchanged, changed []string) int {
	next := len(unchanged) + len(changed)
	for i := len(unchanged) - 1; i >= 0; i-- {
		for next--; next > i; next-- {
			if next >= len(unchanged) && changed[next-len(unchanged)] == unchanged[i] || next < len(unchanged) && unchanged[next] == unchanged[i] {
				break
			}
		}
		if next == i {
			return len(unchanged) - 1 - i
		}
	}
	return len(unchanged)
}

// settleSharedEdits takes the place of an edit that both sides make as certain:
// it lands once, and either place gives the same text.
func settleSharedEdits(target, worker []lineEdit) {
	for ti, wi := 0, 0; ti < len(target) && wi < len(worker); {
		switch {
		case target[ti].sameAs(worker[wi]):
			target[ti].earliest, worker[wi].earliest = target[ti].startIdx, worker[wi].startIdx
			ti++
			wi++
		case target[ti].startIdx < worker[wi].startIdx || target[ti].startIdx == worker[wi].startIdx && target[ti].endIdx < worker[wi].endIdx:
			ti++
		default:
			wi++
		}
	}
}

func (e lineEdit) sameAs(other lineEdit) bool {
	return e.startIdx == other.startIdx && e.endIdx == other.endIdx && slices.Equal(e.repl, other.repl)
}

func editsOverlap(a, b lineEdit) bool {
	if a.earliest < a.startIdx || b.earliest < b.startIdx {
		return a.earliest <= b.endIdx && b.earliest <= a.endIdx
	}
	if a.startIdx == b.startIdx && a.endIdx == b.endIdx {
		return true
	}
	aEnd := a.endIdx
	bEnd := b.endIdx
	if a.startIdx == aEnd && b.startIdx == bEnd {
		return a.startIdx == b.startIdx
	}
	if a.startIdx == aEnd {
		return a.startIdx >= b.startIdx && a.startIdx <= bEnd
	}
	if b.startIdx == bEnd {
		return b.startIdx >= a.startIdx && b.startIdx <= aEnd
	}
	return a.startIdx < bEnd && b.startIdx < aEnd
}

func splitLinesKeepTerm(s string) []string {
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
