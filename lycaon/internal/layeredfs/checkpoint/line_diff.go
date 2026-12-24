package checkpoint

import (
	"slices"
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

func splitLinesKeepTerm(s string) []string {
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
