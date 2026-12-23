package docedit

import "strings"

// gap is the text between two elements of a bracketed collection, or between
// the last one and its bracket: white space, comments and at most one comma.
type gap string

// comma is the offset of the separator, outside comments, or -1.
func (g gap) comma() int {
	comment := false
	for i := range len(g) {
		switch g[i] {
		case '\n':
			comment = false
		case '#':
			comment = true
		case ',':
			if !comment {
				return i
			}
		}
	}
	return -1
}

func (g gap) comments() bool { return strings.Contains(string(g), "#") }

// firstLine splits a gap before its first line break.
func (g gap) firstLine() (line, rest gap) {
	i := strings.IndexByte(string(g), '\n')
	if i < 0 {
		return g, ""
	}
	if i > 0 && g[i-1] == '\r' {
		i--
	}
	return g[:i], g[i:]
}

// lastLine splits a gap before its last line break.
func (g gap) lastLine() (above, last gap) {
	i := strings.LastIndexByte(string(g), '\n')
	if i < 0 {
		return "", g
	}
	if i > 0 && g[i-1] == '\r' {
		i--
	}
	return g[:i], g[i:]
}

func (g gap) withoutComma() gap {
	if i := g.comma(); i >= 0 {
		return g[:i] + g[i+1:]
	}
	return g
}

// joined is the gap left when the element between g and next leaves with the
// comment beside it.
func (g gap) joined(next gap) gap {
	_, below := next.firstLine()
	if !below.comments() {
		return g
	}
	above, _ := g.lastLine()
	if above == "" {
		above = g
	}
	return above + below
}

// bracketed holds the pieces of one bracketed collection.
type bracketed struct {
	open, close gap
	gaps        []gap
	// step is the white space between a comma and a new element.
	step string
}

func (e *editor) bracketed(p *place) bracketed {
	last := len(p.entries) - 1
	b := bracketed{open: gap(e.text[p.start:p.entries[0].from]), close: gap(e.text[p.entries[last].to:p.end])}
	for i := range last {
		b.gaps = append(b.gaps, gap(e.text[p.entries[i].to:p.entries[i+1].from]))
	}
	for _, g := range append([]gap{b.open}, b.gaps...) {
		if _, lead := g.lastLine(); strings.Contains(string(lead), "\n") {
			b.step = string(lead)
			return b
		}
	}
	if len(b.gaps) > 0 {
		b.step = string(b.gaps[0][b.gaps[0].comma()+1:])
	} else {
		b.step = e.stepDefault(p)
	}
	return b
}

// stepDefault is the space after a comma where the collection shows none.
func (e *editor) stepDefault(p *place) string {
	if w, ok := e.lang.(*jsonWriter); ok && w.compact {
		return ""
	}
	return " "
}

// brackets composes a bracketed collection from the pieces that stay, in the
// order the program gave them.
func (e *editor) brackets(p *place, was, now *Value, pairs plan) (string, error) {
	b := e.bracketed(p)
	kept := pairs.kept()
	moved := !pairs.inOrder()
	if moved {
		kept = sorted(kept)
		for _, g := range append(b.gaps, b.open, b.close) {
			if g.comments() {
				return "", e.unsayable("comment", p)
			}
		}
	}
	pieces, err := e.bracketPieces(p, was, now, pairs)
	if err != nil {
		return "", err
	}
	if len(kept) == 0 {
		return string(b.open) + strings.Join(pieces, ","+b.step) + string(b.close), nil
	}
	var out strings.Builder
	out.WriteString(string(b.opening(kept[0])))
	placed := 0
	for j, piece := range pieces {
		if pairs[j] == fresh {
			if placed == len(kept) {
				continue
			}
			out.WriteString(piece + "," + b.step)
			continue
		}
		out.WriteString(piece)
		placed++
		if placed < len(kept) {
			g := b.gaps[kept[placed-1]]
			for k := kept[placed-1] + 1; k < kept[placed]; k++ {
				g = g.joined(b.gaps[k])
			}
			out.WriteString(string(g))
		}
	}
	tail := b.closing(kept[len(kept)-1])
	added := trailingFresh(pairs, pieces)
	if len(added) == 0 {
		return out.String() + string(tail), nil
	}
	beside, below := tail.firstLine()
	if below == "" && !strings.Contains(b.step, "\n") {
		beside, below = "", tail
	}
	comma := ""
	if tail.comma() >= 0 {
		comma = ","
		below = below.withoutComma()
	}
	out.WriteString("," + string(beside.withoutComma()) + b.step + strings.Join(added, ","+b.step) + comma + string(below))
	return out.String(), nil
}

func trailingFresh(pairs plan, pieces []string) []string {
	from := len(pairs)
	for from > 0 && pairs[from-1] == fresh {
		from--
	}
	return pieces[from:]
}

// opening is the text before the first element that stays.
func (b bracketed) opening(first int) gap {
	open := b.open
	for i := range first {
		_, below := b.gaps[i].firstLine()
		if below.comments() {
			above, _ := open.lastLine()
			if above == "" {
				above = open
			}
			open = above + below
		}
	}
	return open
}

// closing is the text after the last element that stays.
func (b bracketed) closing(last int) gap {
	if last == len(b.gaps) {
		return b.close
	}
	beside, _ := b.gaps[last].firstLine()
	beside = beside.withoutComma()
	if !beside.comments() {
		beside = ""
	}
	_, below := b.close.firstLine()
	if below == "" {
		return b.close
	}
	if b.close.comma() >= 0 {
		beside = "," + beside
	}
	return beside + below
}

// bracketPieces composes every element of the result.
func (e *editor) bracketPieces(p *place, was, now *Value, pairs plan) ([]string, error) {
	pieces := make([]string, now.size())
	for j := range now.size() {
		m := now.child(j)
		piece, err := e.at(stepName(m, j), func() (string, error) {
			if pairs[j] == fresh {
				return e.freshElement(p, m, now.Kind)
			}
			return e.bracketEntry(p.entries[pairs[j]], was.child(pairs[j]), m, now.Kind)
		})
		if err != nil {
			return nil, err
		}
		pieces[j] = piece
	}
	return pieces, nil
}

func (e *editor) freshElement(p *place, m Member, kind Kind) (string, error) {
	first := p.entries[0]
	lead, spread := e.indentation(first.from)
	if len(first.value.entries) > 0 {
		spread = spread && strings.Contains(e.text[first.from:first.to], "\n")
	}
	value, err := e.lang.inline(m.Value, lead, spread)
	if err != nil || kind == Sequence {
		return value, err
	}
	key, err := e.lang.inlineKey(m)
	return key + value, err
}

func (e *editor) bracketEntry(at entry, was, now Member, kind Kind) (string, error) {
	if at.explicit && !(was.Key == now.Key && same(was.Value, now.Value)) {
		return "", e.unsayable("complex_key", at.value)
	}
	if kind == Sequence {
		return e.flow(at.value, was.Value, now.Value)
	}
	if memberComments(was) != memberComments(now) {
		return "", e.unsayable("comment", at.value)
	}
	key := e.text[at.from:at.value.start]
	if was.Key != now.Key || was.KeyMeta != now.KeyMeta {
		fresh, err := e.lang.inlineKey(now)
		if err != nil {
			return "", err
		}
		key = fresh
	}
	value, err := e.flow(at.value, bare(was.Value), bare(now.Value))
	return key + value + e.text[at.value.end:at.to], err
}
