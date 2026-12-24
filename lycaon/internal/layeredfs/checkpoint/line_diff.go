package checkpoint

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/textfile"
)

// lineEdit replaces the base lines from startIdx to endIdx.
type lineEdit struct {
	startIdx int
	endIdx   int
	repl     []string
}

// diffLines lists the edits that turn base into mod, in order and with an
// unchanged line between any two. A part that differs too much to compare is
// one edit, so another change inside it is a conflict. Of equal lines the first
// one counts as unchanged, so that both sides of a merge put the same insertion
// or removal in the same place.
func diffLines(base, mod []string) []lineEdit {
	var edits []lineEdit
	basePos, modPos := 0, 0
	editUpTo := func(baseEnd, modEnd int) {
		if basePos < baseEnd || modPos < modEnd {
			edits = append(edits, lineEdit{startIdx: basePos, endIdx: baseEnd, repl: mod[modPos:modEnd]})
		}
		basePos, modPos = baseEnd+1, modEnd+1
	}
	for j, i := range textfile.AlignLines(base, mod).Before {
		if i < 0 {
			continue
		}
		if at := slices.Index(mod[modPos:j], base[i]); at >= 0 {
			j = modPos + at
		} else if at := slices.Index(base[basePos:i], base[i]); at >= 0 && modPos == j {
			i = basePos + at
		}
		editUpTo(i, j)
	}
	editUpTo(len(base), len(mod))
	return edits
}

func splitLinesKeepTerm(s string) []string {
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
