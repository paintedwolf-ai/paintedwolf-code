//go:build !race

package textfile

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

// lineChange is one change of the model, with what it chose itself.
type lineChange struct {
	undone bool
	// ended lines got eol. An added line that followed had the file's one ending.
	ended           []int
	eol             string
	added           int
	followed        bool
	edited, removed int
	// undoes is the number of the change that this one took back, from one on.
	undoes int
}

type modelLine struct {
	id        int
	body, eol string
}

const modelLines = 3

// replay is the rule in its plainest form: the changes that stay, made again
// without the others.
func replay(endings [modelLines]string, changes []lineChange, stays func(int) bool) []modelLine {
	var lines []modelLine
	for i, eol := range endings {
		lines = append(lines, modelLine{id: i + 1, body: fmt.Sprintf("line %d", i+1), eol: eol})
	}
	for n, c := range changes {
		if !stays(n) {
			continue
		}
		one := fileEnding(lines)
		lines = slices.DeleteFunc(lines, func(l modelLine) bool { return l.id == c.removed })
		for i := range lines {
			if slices.Contains(c.ended, lines[i].id) {
				lines[i].eol = c.eol
			}
			if lines[i].id == c.edited {
				lines[i].body += fmt.Sprintf(" change %d", n)
			}
		}
		if c.added != 0 {
			line := modelLine{id: c.added, body: fmt.Sprintf("line %d", c.added), eol: c.eol}
			if c.followed && one != "" {
				line.eol = one
			}
			lines = append(lines, line)
		}
	}
	return lines
}

func fileEnding(lines []modelLine) string {
	if len(lines) == 0 || slices.ContainsFunc(lines, func(l modelLine) bool { return l.eol != lines[0].eol }) {
		return ""
	}
	return lines[0].eol
}

func modelText(lines []modelLine) string {
	var out strings.Builder
	for _, line := range lines {
		out.WriteString(line.body + line.eol)
	}
	return out.String()
}

// nextChanges are the changes that can follow in a file with lines.
func nextChanges(lines []modelLine, number int) []lineChange {
	var out []lineChange
	convert := func(eol string, lines []modelLine) {
		var ended []int
		for _, line := range lines {
			if line.eol != eol {
				ended = append(ended, line.id)
			}
		}
		if len(ended) > 0 {
			out = append(out, lineChange{ended: ended, eol: eol})
		}
	}
	for _, eol := range []string{"\n", "\r\n"} {
		convert(eol, lines)
		if len(lines) > 1 {
			convert(eol, lines[:1])
			convert(eol, lines[len(lines)-1:])
		}
		out = append(out, lineChange{added: modelLines + 1 + number, eol: eol, followed: eol == fileEnding(lines)})
	}
	for _, line := range lines {
		switch line.id {
		case 1:
			out = append(out, lineChange{edited: 1})
		case modelLines:
			out = append(out, lineChange{removed: modelLines})
		}
	}
	return out
}

// history follows files through changes, of which the undone ones do not count:
// a turn that is undone now, one that was undone before, and that undo.
func history(files []string, changes []lineChange, back map[int]bool) *EndingHistory {
	h := NewEndingHistory(files[0])
	for n, c := range changes {
		h.Change(files[n+1], c.undone || back[n] || c.undoes > 0)
	}
	return h
}

type modelRun struct {
	t       *testing.T
	endings [modelLines]string
	orders  *int
}

// extend checks what an undo leaves now, and passes to every next change: of an
// undone turn, of another chat, and the undo of the other chat's last one, which
// may be an undo itself.
func (r modelRun) extend(changes []lineChange, files []string, back map[int]bool, path string, left int) {
	*r.orders++
	want := modelText(replay(r.endings, changes, func(n int) bool { return !back[n] && !changes[n].undone }))
	if got, known := history(files, changes, back).Apply(strings.ReplaceAll(want, "\r\n", "\n")); !known || got != want {
		r.t.Fatalf("%q%s:\nleaves %q, known %v\nwant   %q", r.endings, path, got, known, want)
	}
	if left == 0 {
		return
	}
	present := func(back map[int]bool, changes []lineChange) []modelLine {
		return replay(r.endings, changes, func(n int) bool { return !back[n] })
	}
	for _, change := range nextChanges(present(back, changes), len(changes)) {
		for _, undone := range []bool{true, false} {
			change.undone = undone
			next := append(slices.Clone(changes), change)
			r.extend(next, append(slices.Clone(files), modelText(present(back, next))), back, fmt.Sprintf("%s %+v", path, change), left-1)
		}
	}
	for n := len(changes) - 1; n >= 0; n-- {
		if changes[n].undone || back[n] {
			continue
		}
		undo := maps.Clone(back)
		undo[n] = true
		if again := changes[n].undoes; again > 0 {
			delete(undo, again-1)
		}
		next := append(slices.Clone(changes), lineChange{undoes: n + 1})
		r.extend(next, append(slices.Clone(files), modelText(present(undo, changes))), undo, fmt.Sprintf("%s undo of %d", path, n), left-1)
		break
	}
}

func TestEndingHistoryIsTheReplayOfTheChangesThatStay(t *testing.T) {
	t.Parallel()
	for _, endings := range [][modelLines]string{{"\n", "\n", "\n"}, {"\r\n", "\n", "\r\n"}, {"\n", "\n", "\r\n"}} {
		t.Run(fmt.Sprintf("%q", endings), func(t *testing.T) {
			t.Parallel()
			orders := 0
			modelRun{t, endings, &orders}.extend(nil, []string{modelText(replay(endings, nil, nil))}, map[int]bool{}, "", 4)
			t.Logf("%d orders", orders)
		})
	}
}
