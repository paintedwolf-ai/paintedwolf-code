package checkpoint

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/textfile"
)

// lineEdit replaces the base lines from startIdx to endIdx. Next to equal lines
// an insertion or a removal gives the same text from an earlier start too, and
// earliest is the first of them.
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

// earliestStart moves an insertion or a removal back while the line before it
// equals its last line, but not into the edit before it.
func earliestStart(base []string, previousEnd int, edit lineEdit) int {
	moved := edit.repl
	if len(moved) == 0 {
		moved = base[edit.startIdx:edit.endIdx]
	} else if edit.startIdx < edit.endIdx {
		return edit.startIdx
	}
	start := edit.startIdx
	for ; start > previousEnd; start-- {
		last := len(moved) - 1 - (edit.startIdx - start)
		if last >= 0 && base[start-1] != moved[last] || last < 0 && base[start-1] != base[start-1+len(moved)] {
			break
		}
	}
	return start
}

func splitLinesKeepTerm(s string) []string {
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
