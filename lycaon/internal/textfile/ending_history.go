package textfile

import "strings"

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
	// undone marks the text of an undone change. A line that such a change
	// added is not part of the file without it.
	undone, added bool
}

// NewEndingHistory starts at a file that no undone change has reached yet.
func NewEndingHistory(text string) *EndingHistory {
	h := &EndingHistory{}
	for _, line := range splitRawLines(text) {
		h.lines = append(h.lines, historyLine{now: line, body: line.body, eol: line.eol})
	}
	return h
}

// Clone keeps the present state for a later Restore.
func (h *EndingHistory) Clone() *EndingHistory {
	return &EndingHistory{lines: append([]historyLine(nil), h.lines...)}
}

// Change passes to the file that a change left.
func (h *EndingHistory) Change(text string, undone bool) {
	h.step(text, undone, nil)
}

// Restore passes to the file that an earlier undo left, or the taking back of
// one, which went back to earlier. The lines it brings back are the ones they were
// there. It reports whether it wrote text of an undone change anew.
func (h *EndingHistory) Restore(text string, earlier *EndingHistory) (rewritten bool) {
	return h.step(text, false, earlier)
}

type endingStep struct {
	undone bool
	// fileEOL is the one ending of the whole file, and keptEOL the one it has
	// without the undone changes. They are empty where endings differ.
	fileEOL, keptEOL string
	// source holds, for a line of the new file, the restored line it is, if any.
	source    []*historyLine
	next      []historyLine
	rewritten bool
}

func (h *EndingHistory) step(text string, undone bool, earlier *EndingHistory) bool {
	after := splitRawLines(text)
	present := h.present()
	s := endingStep{undone: undone, fileEOL: oneEOL(present, func(l *historyLine) string { return l.now.eol }), keptEOL: h.keptEOL(),
		source: make([]*historyLine, len(after)), next: make([]historyLine, 0, len(h.lines)+len(after))}
	if earlier != nil {
		lines := earlier.present()
		for j, i := range AlignLines(nowBodies(lines), lineBodies(after)).Before {
			if i >= 0 && lines[i].now.eol == after[j].eol {
				s.source[j] = lines[i]
			}
		}
	}
	places := make([]int, 0, len(present))
	for i := range h.lines {
		if !h.lines[i].removed {
			places = append(places, i)
		}
	}
	alignment := AlignLines(nowBodies(present), lineBodies(after))
	unplaced := alignment.unplaced(len(after))
	from, at := 0, 0
	for j := 0; j <= len(after); j++ {
		to := len(h.lines)
		if j < len(after) {
			if alignment.Before[j] < 0 {
				continue
			}
			to = places[alignment.Before[j]]
		}
		s.gap(h.lines[from:to], after[at:j], s.source[at:j], j > at && unplaced[at])
		if j < len(after) {
			line := h.lines[to]
			line.eol = s.changedEOL(&line, after[j].eol, s.source[j])
			if line.body == line.now.body {
				line.body = after[j].body
			}
			line.now = after[j]
			s.next = append(s.next, line)
		}
		from, at = to+1, j+1
	}
	h.lines = s.next
	return s.rewritten
}

// gap passes the lines between two unchanged ones. As many new lines as old
// ones are the same lines with another text.
func (s *endingStep) gap(old []historyLine, after []rawLine, source []*historyLine, unplaced bool) {
	var replaced []*historyLine
	for i := range old {
		if !old[i].removed {
			replaced = append(replaced, &old[i])
			s.rewritten = s.rewritten || old[i].undone
		}
	}
	paired := len(replaced) == len(after) && !unplaced
	added := make([]historyLine, len(after))
	returned := make(map[int]bool)
	for j, line := range after {
		switch {
		case source[j] != nil:
			added[j] = *source[j]
			added[j].now = line
			for i := range old {
				if old[i].removed && !returned[i] && old[i].body == line.body {
					returned[i], added[j].undone = true, true
					break
				}
			}
			s.rewritten = s.rewritten || added[j].undone
		case paired:
			added[j] = s.changed(*replaced[j], line)
		default:
			added[j] = s.added(line, replaced)
		}
	}
	placed := false
	for i, line := range old {
		if line.removed {
			if !returned[i] {
				s.next = append(s.next, line)
			}
			continue
		}
		if paired {
			s.next, added = append(s.next, added[0]), added[1:]
			continue
		}
		if s.undone && !line.added {
			line.body, line.removed, line.undone, line.now = strings.Clone(line.body), true, true, rawLine{}
			s.next = append(s.next, line)
		}
		if !s.undone && !placed {
			s.next, placed = append(s.next, added...), true
		}
	}
	if !paired && !placed {
		s.next = append(s.next, added...)
	}
}

// changed is a line with another text.
func (s *endingStep) changed(line historyLine, after rawLine) historyLine {
	line.eol = s.changedEOL(&line, after.eol, nil)
	if s.undone {
		line.body, line.undone = strings.Clone(line.body), true
	} else {
		line.body, line.added = after.body, false
	}
	line.now = after
	return line
}

// changedEOL is the ending of a line that a step passes on with the ending after.
func (s *endingStep) changedEOL(line *historyLine, after string, source *historyLine) string {
	switch {
	case s.undone || after == line.now.eol:
		return line.eol
	case source != nil:
		return source.eol
	case line.now.eol == "":
		return s.addedEOL(after)
	}
	return after
}

// added is a new line. Where it may also be one of the replaced lines, its
// ending is known if it is the same either way.
func (s *endingStep) added(after rawLine, replaced []*historyLine) historyLine {
	line := historyLine{now: after, body: after.body, eol: s.addedEOL(after.eol), undone: s.undone, added: s.undone}
	if after.eol == "" {
		return line
	}
	for _, old := range replaced {
		if eol := s.changedEOL(old, after.eol, nil); eol != "" && eol != line.eol {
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
