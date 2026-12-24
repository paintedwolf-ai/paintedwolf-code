package grammar

import (
	"slices"
	"strings"
)

// Edit replaces Text[At:End] of a source with Put.
type Edit struct {
	At, End int
	Put     string
}

// Break is a source after edits such as a person leaves while typing.
type Break struct {
	Text  string
	edits []Edit
}

func newBreak(text string, edits ...Edit) Break {
	slices.SortFunc(edits, func(a, b Edit) int { return a.At - b.At })
	var out strings.Builder
	from := 0
	for _, e := range edits {
		out.WriteString(text[from:e.At])
		out.WriteString(e.Put)
		from = e.End
	}
	out.WriteString(text[from:])
	return Break{out.String(), edits}
}

// Now is where a span of the source stands after the edits. It is false for a
// span that an edit touches.
func (b Break) Now(start, end int) (int, bool) {
	shift := 0
	for _, e := range b.edits {
		if e.At >= end {
			break
		}
		if e.End > start {
			return 0, false
		}
		shift += len(e.Put) - (e.End - e.At)
	}
	return start + shift, true
}

const noise = " ) ] = } "

// Breaks breaks a source at places spread over it: noise, a closing brace
// removed, half a line, an open string, an open bracket and an open block, and
// some of them together.
func Breaks(lang, text string) (out []Break) {
	for _, at := range places(text, 16) {
		out = append(out, newBreak(text, Edit{at, at, noise}))
	}
	var typed []Edit
	for _, from := range []int{len(text) / 4, len(text) * 3 / 5} {
		typed = append(typed, edits(lang, text, from)...)
	}
	for i, e := range typed {
		out = append(out, newBreak(text, e))
		if later := typed[(i+len(typed)/2+1)%len(typed)]; later.At > e.End {
			out = append(out, newBreak(text, e, later))
		}
	}
	return out
}

func edits(lang, text string, from int) (out []Edit) {
	if at := strings.IndexByte(text[from:], '}'); at >= 0 {
		out = append(out, Edit{from + at, from + at + 1, ""})
	}
	starts := places(text[from:], len(text))
	if len(starts) == 0 {
		return out
	}
	at := from + starts[0]
	end := len(text)
	if n := strings.IndexByte(text[at:], '\n'); n >= 0 {
		end = at + n
	}
	block := "if (x) {"
	switch lang {
	case "go", "rust", "swift", "cairo":
		block = "if x {"
	case "python":
		block = "if x:"
	}
	return append(out,
		Edit{at + (end-at)/2, end, ""},
		Edit{end, end, "\nx = \"abc"},
		Edit{end, end, "\nrun(value, "},
		Edit{end, end, "\n" + block},
	)
}

// places spreads at most n token starts over a source.
func places(text string, n int) (out []int) {
	var all []int
	for i := 1; i < len(text); i++ {
		if strings.ContainsRune(" \n(){};", rune(text[i-1])) {
			all = append(all, i)
		}
	}
	for i := 0; i < len(all); i += max(1, len(all)/n) {
		out = append(out, all[i])
	}
	return out
}
