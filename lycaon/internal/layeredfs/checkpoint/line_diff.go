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
