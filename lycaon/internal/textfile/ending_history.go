package textfile

import (
	"slices"
	"strings"
)

// unknownEOL marks a line whose ending without the undone changes the history
// does not show.
const unknownEOL = "?"

// EndingHistory follows a file's lines through its changes and holds the ending
// each has without the undone ones. A change that stays gives an ending to the
// lines it adds or whose ending it changes. A line added with the one ending
// that the whole file had made no choice and follows the file.
type EndingHistory struct {
	// lines are the file's present lines and, in between, those that only
	// undone changes removed.
	lines []historyLine
}

type historyLine struct {
	// now is the line in the present file, unless an undone change removed it.
	now     rawLine
	removed bool
	// body and eol are the line without the undone changes.
	body, eol string
	// added marks a line that an undone change added. It is not part of the file
	// without it.
	added bool
}

// NewEndingHistory starts at a file that no undone change has reached yet.
func NewEndingHistory(text string) *EndingHistory {
	h := &EndingHistory{}
	for _, line := range splitRawLines(text) {
		h.lines = append(h.lines, historyLine{now: line, body: line.body, eol: line.eol})
	}
	return h
}

// Change passes to the file that a change left.
func (h *EndingHistory) Change(text string, undone bool) {
	after := splitRawLines(text)
	present := h.present()
	places := make([]int, 0, len(present))
	for i := range h.lines {
		if !h.lines[i].removed {
			places = append(places, i)
		}
	}
	alignment := AlignLines(nowBodies(present), lineBodies(after))
	unplaced := alignment.unplaced(len(after))
	s := endingStep{undone: undone, fileEOL: oneEOL(present, func(l *historyLine) string { return l.now.eol }), keptEOL: h.keptEOL(),
		next: make([]historyLine, 0, len(h.lines)+len(after))}
	from, at := 0, 0
	for j, i := range alignment.Before {
		if i < 0 {
			continue
		}
		s.gap(h.lines[from:places[i]], after[at:j], j > at && unplaced[at])
		line := h.lines[places[i]]
		line.eol = s.changedEOL(&line, after[j].eol)
		if line.body == line.now.body {
			line.body = after[j].body
		}
		line.now = after[j]
		s.next = append(s.next, line)
		from, at = places[i]+1, j+1
	}
	s.gap(h.lines[from:], after[at:], at < len(after) && unplaced[at])
	h.lines = s.next
}

type endingStep struct {
	undone bool
	// fileEOL is the one ending of the whole file, and keptEOL the one it has
	// without the undone changes. They are empty where endings differ.
	fileEOL, keptEOL string
	next             []historyLine
}

// gap passes the lines between two unchanged ones. A line that one undone change
// removed and another brings back is the same line.
func (s *endingStep) gap(old []historyLine, after []rawLine, unplaced bool) {
	if s.undone {
		from, at := 0, 0
		for j, line := range after {
			i := slices.IndexFunc(old[from:], func(l historyLine) bool { return l.removed && l.body == line.body })
			if i < 0 {
				continue
			}
			i += from
			s.changedLines(old[from:i], after[at:j], unplaced)
			returned := old[i]
			returned.now, returned.removed = line, false
			s.next = append(s.next, returned)
			from, at = i+1, j+1
		}
		old, after = old[from:], after[at:]
	}
	s.changedLines(old, after, unplaced)
}

// changedLines passes lines that all changed. As many new ones as old ones are
// the same lines with another text.
func (s *endingStep) changedLines(old []historyLine, after []rawLine, unplaced bool) {
	var replaced []*historyLine
	for i := range old {
		if !old[i].removed {
			replaced = append(replaced, &old[i])
		}
	}
	paired := len(replaced) == len(after) && !unplaced
	added := make([]historyLine, len(after))
	for j, line := range after {
		if paired {
			added[j] = s.changed(*replaced[j], line)
		} else {
			added[j] = s.added(line, replaced)
		}
	}
	placed := false
	for _, line := range old {
		switch {
		case line.removed:
			s.next = append(s.next, line)
		case paired:
			s.next, added = append(s.next, added[0]), added[1:]
		case s.undone:
			if !line.added {
				line.body, line.removed, line.now = strings.Clone(line.body), true, rawLine{}
				s.next = append(s.next, line)
			}
		case !placed:
			s.next, placed = append(s.next, added...), true
		}
	}
	if !paired && !placed {
		s.next = append(s.next, added...)
	}
}

// changed is a line with another text.
func (s *endingStep) changed(line historyLine, after rawLine) historyLine {
	line.eol = s.changedEOL(&line, after.eol)
	if s.undone {
		line.body = strings.Clone(line.body)
	} else {
		line.body, line.added = after.body, false
	}
	line.now = after
	return line
}

// changedEOL is the ending of a line that a step passes on with the ending after.
func (s *endingStep) changedEOL(line *historyLine, after string) string {
	switch {
	case s.undone || after == line.now.eol:
		return line.eol
	case line.now.eol == "":
		return s.addedEOL(after)
	}
	return after
}

// added is a new line. Where it may also be one of the replaced lines, its
// ending is known if it is the same either way.
func (s *endingStep) added(after rawLine, replaced []*historyLine) historyLine {
	line := historyLine{now: after, body: after.body, eol: s.addedEOL(after.eol), added: s.undone}
	if after.eol == "" {
		return line
	}
	for _, old := range replaced {
		if eol := s.changedEOL(old, after.eol); eol != "" && eol != line.eol {
			line.eol = unknownEOL
		}
	}
	return line
}

func (s *endingStep) addedEOL(eol string) string {
	if eol != "" && s.keptEOL != "" && (s.undone || eol == s.fileEOL) {
		return s.keptEOL
	}
	return eol
}

// Apply gives LF-normalized text, the file's without the undone changes, the
// endings of its lines. It reports false if one of them is not known.
func (h *EndingHistory) Apply(text string) (string, bool) {
	var kept []*historyLine
	for i := range h.lines {
		if !h.lines[i].added {
			kept = append(kept, &h.lines[i])
		}
	}
	lines := splitRawLines(text)
	bodies := make([]string, len(kept))
	for i, line := range kept {
		bodies[i] = line.body
	}
	alignment := AlignLines(bodies, lineBodies(lines))
	unplaced := alignment.unplaced(len(lines))
	found := make([]string, len(lines))
	paired := make([]bool, len(kept))
	for j, i := range alignment.Before {
		if i >= 0 {
			found[j], paired[i] = kept[i].eol, true
		}
	}
	elsewhere := make(map[string][]*historyLine)
	for i, line := range kept {
		if !paired[i] {
			elsewhere[line.body] = append(elsewhere[line.body], line)
		}
	}
	keptEOL := h.keptEOL()
	var out strings.Builder
	out.Grow(len(text) + len(lines))
	for from, at := 0, 0; at < len(lines); {
		if i := alignment.Before[at]; i >= 0 {
			from, at = i+1, at+1
			continue
		}
		end, to := at, len(kept)
		for end < len(lines) && alignment.Before[end] < 0 {
			end++
		}
		if end < len(lines) {
			to = alignment.Before[end]
		}
		gap := kept[from:to]
		for j := at; j < end; j++ {
			found[j] = oneEOL(elsewhere[lines[j].body], (*historyLine).keptLineEOL)
			if found[j] == "" && len(gap) == end-at && !unplaced[at] {
				found[j] = gap[j-at].eol
			}
			if found[j] == "" {
				found[j] = oneEOL(gap, (*historyLine).keptLineEOL)
			}
		}
		at = end
	}
	for j, line := range lines {
		out.WriteString(line.body)
		if line.eol == "" {
			continue
		}
		eol := found[j]
		if eol == "" {
			eol = keptEOL
		}
		if eol == "" || eol == unknownEOL {
			return "", false
		}
		out.WriteString(eol)
	}
	return out.String(), true
}

func (h *EndingHistory) present() []*historyLine {
	out := make([]*historyLine, 0, len(h.lines))
	for i := range h.lines {
		if !h.lines[i].removed {
			out = append(out, &h.lines[i])
		}
	}
	return out
}

func (l *historyLine) keptLineEOL() string { return l.eol }

// keptEOL is the one ending that the file has without the undone changes.
func (h *EndingHistory) keptEOL() string {
	var kept []*historyLine
	for i := range h.lines {
		if !h.lines[i].added {
			kept = append(kept, &h.lines[i])
		}
	}
	return oneEOL(kept, (*historyLine).keptLineEOL)
}

// oneEOL is the ending that all lines with one have, or empty.
func oneEOL(lines []*historyLine, of func(*historyLine) string) string {
	one := ""
	for _, line := range lines {
		eol := of(line)
		if eol == unknownEOL || eol != "" && one != "" && eol != one {
			return ""
		}
		if eol != "" {
			one = eol
		}
	}
	return one
}

func nowBodies(lines []*historyLine) []string {
	bodies := make([]string, len(lines))
	for i, line := range lines {
		bodies[i] = line.now.body
	}
	return bodies
}

// unplaced marks the later lines in a gap that was not compared.
func (a LineAlignment) unplaced(after int) []bool {
	marked := make([]bool, after)
	for _, gap := range a.Unresolved {
		for j := gap.AfterStart; j < gap.AfterEnd; j++ {
			marked[j] = true
		}
	}
	return marked
}
