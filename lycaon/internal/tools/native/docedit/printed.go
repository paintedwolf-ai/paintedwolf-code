package docedit

import (
	"regexp"
	"slices"
	"strings"
)

// Printed carries a change between two prints of a document over to the text
// itself. before is the print of the unchanged document and after the print of
// the result. ok is false when a changed part of the print does not stand for
// exactly one part of the text.
func Printed(text, before, after string) (edited string, ok bool) {
	if before == after {
		return text, true
	}
	m := merge{
		text: strings.SplitAfter(text, "\n"), before: strings.SplitAfter(before, "\n"), after: strings.SplitAfter(after, "\n"),
		key: lineKey, equal: alignedLines, within: mergeLine,
	}
	return m.run()
}

// SamePrint compares two prints. A reader may shorten a number it did not
// change, so numbers compare by value.
func SamePrint(a, b string) bool {
	return a == b || canonicalNumbers(a) == canonicalNumbers(b)
}

var (
	lineLayout  = regexp.MustCompile("[\\s\"'=:;,\\[\\]]+")
	lineToken   = regexp.MustCompile(`[\p{L}\p{N}_.+\-]+|\s+|.`)
	lineNumber  = regexp.MustCompile(`^[+-]?[0-9]+(?:\.[0-9]*)?(?:[eE][+-]?[0-9]+)?$`)
	lineColumns = regexp.MustCompile(`[ \t]*([=:])[ \t]*`)
)

func canonicalNumbers(text string) string {
	return lineToken.ReplaceAllStringFunc(text, func(token string) string {
		if lineNumber.MatchString(token) {
			return CanonicalNumber(token)
		}
		return token
	})
}

// lineKey is what a line states without the layout a printer chooses.
func lineKey(line string) string {
	return strings.TrimSpace(lineLayout.ReplaceAllString(canonicalNumbers(line), " "))
}

// alignedLines compares two printed lines without the columns, which a
// printer moves when a neighbour's key changes its length.
func alignedLines(a, b string) bool {
	return a == b || lineColumns.ReplaceAllString(a, "$1") == lineColumns.ReplaceAllString(b, "$1")
}

func tokenKey(token string) string {
	switch strings.TrimSpace(token) {
	case "", `"`, "'":
		return ""
	}
	return canonicalNumbers(token)
}

// mergeLine changes only the changed words of a line. Separators count unless
// the text writes them otherwise than the printer.
func mergeLine(text, before, after string) (string, bool) {
	m := merge{
		text: lineToken.FindAllString(text, -1), before: lineToken.FindAllString(before, -1), after: lineToken.FindAllString(after, -1),
		key: tokenKey, equal: func(a, b string) bool { return a == b },
	}
	if edited, ok := m.run(); ok {
		return edited, true
	}
	m.key = lineKey
	return m.run()
}

// merge applies the difference of before and after to text, part by part.
type merge struct {
	text, before, after []string
	key                 func(string) string
	equal               func(a, b string) bool
	// within merges one changed part instead of replacing it.
	within func(text, before, after string) (string, bool)
}

// hunk replaces before[from:to] by after[start:end].
type hunk struct{ from, to, start, end int }

// Positions of parts of the print that stand nowhere certain in the text.
const (
	// layoutOnly is white space or a quote, which the text may lack.
	layoutOnly = -1
	// severalPlaces could be meant by more than one part.
	severalPlaces = -2
)

func (m *merge) run() (string, bool) {
	at, ok := m.embed()
	if !ok {
		return "", false
	}
	hunks, ok := m.hunks()
	if !ok {
		return "", false
	}
	out := &strings.Builder{}
	next := 0
	for _, h := range hunks {
		if !m.certain(h, at) {
			return "", false
		}
		if next, ok = m.change(out, h, at, next); !ok {
			return "", false
		}
	}
	out.WriteString(strings.Join(m.text[next:], ""))
	return out.String(), true
}

// change writes the text up to a hunk and the hunk itself. It returns where
// the untouched text goes on.
func (m *merge) change(out *strings.Builder, h hunk, at []int, next int) (int, bool) {
	var parts []int
	for i := h.from; i < h.to; i++ {
		if at[i] >= 0 {
			parts = append(parts, at[i])
		}
	}
	if m.within != nil && len(parts) == h.to-h.from && len(parts) == h.end-h.start {
		for n, t := range parts {
			out.WriteString(strings.Join(m.text[next:t], ""))
			line, ok := m.within(m.text[t], m.before[h.from+n], m.after[h.start+n])
			if !ok {
				return next, false
			}
			out.WriteString(line)
			next = t + 1
		}
		return next, true
	}
	added := strings.Join(m.after[h.start:h.end], "")
	if len(parts) == 0 && m.key(added) == "" {
		return next, true
	}
	first := next
	for i := h.from - 1; len(parts) == 0 && i >= 0; i-- {
		if at[i] >= 0 {
			first = max(first, at[i]+1)
			break
		}
	}
	stop := first
	if len(parts) > 0 {
		first, stop = parts[0], parts[len(parts)-1]+1
	}
	first, stop = m.quotes(h, first, stop)
	out.WriteString(strings.Join(m.text[next:max(first, next)], ""))
	if m.within != nil && added != "" && out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") {
		out.WriteString("\n")
	}
	out.WriteString(added)
	for t := first; t < stop; t++ {
		if m.within != nil && !slices.Contains(parts, t) {
			out.WriteString(m.text[t])
		}
	}
	return stop, true
}

// quotes widens a replaced word to the quotes around it when the new word
// brings its own.
func (m *merge) quotes(h hunk, first, stop int) (int, int) {
	if m.within != nil || h.start == h.end || first == 0 || stop >= len(m.text) {
		return first, stop
	}
	brings := func(s string) bool { return s == `"` || s == "'" }
	if brings(m.after[h.start]) && brings(m.text[first-1]) && m.text[stop] == m.text[first-1] {
		return first - 1, stop + 1
	}
	return first, stop
}

// embed finds each part of the print in the text, in order.
func (m *merge) embed() ([]int, bool) {
	at := make([]int, len(m.before))
	t := 0
	for i, part := range m.before {
		if at[i] = layoutOnly; m.key(part) == "" {
			continue
		}
		for t < len(m.text) && m.key(m.text[t]) != m.key(part) {
			t++
		}
		if t == len(m.text) {
			return nil, false
		}
		at[i] = t
		t++
	}
	t = len(m.text) - 1
	for i := len(m.before) - 1; i >= 0; i-- {
		if at[i] == layoutOnly {
			continue
		}
		for m.key(m.text[t]) != m.key(m.before[i]) {
			t--
		}
		if at[i] != t {
			at[i] = severalPlaces
		}
		t--
	}
	return at, true
}

// certain reports whether a change has one place in the text, and whether
// removing a neighbour that prints the same would give the same text.
func (m *merge) certain(h hunk, at []int) bool {
	for i := max(h.from-1, 0); i < min(h.to+1, len(at)); i++ {
		if at[i] == severalPlaces {
			return false
		}
	}
	if h.start != h.end || h.from == h.to {
		return true
	}
	twin := func(i, j int) bool {
		return i >= 0 && j < len(at) && at[i] >= 0 && at[j] >= 0 && m.before[i] == m.before[j] && m.text[at[i]] != m.text[at[j]]
	}
	return !twin(h.from, h.to) && !twin(h.from-1, h.to-1)
}

// hunks is the difference between the two prints.
func (m *merge) hunks() ([]hunk, bool) {
	b, a := m.before, m.after
	lead := 0
	for lead < len(b) && lead < len(a) && m.equal(b[lead], a[lead]) {
		lead++
	}
	tail := 0
	for tail < len(b)-lead && tail < len(a)-lead && m.equal(b[len(b)-1-tail], a[len(a)-1-tail]) {
		tail++
	}
	b, a = b[lead:len(b)-tail], a[lead:len(a)-tail]
	if len(a) > 0 && len(b) > maxAlignment/len(a) {
		return nil, false
	}
	width := len(a) + 1
	longest := make([]int32, (len(b)+1)*width)
	for i := len(b) - 1; i >= 0; i-- {
		for j := len(a) - 1; j >= 0; j-- {
			if m.equal(b[i], a[j]) {
				longest[i*width+j] = longest[(i+1)*width+j+1] + 1
			} else {
				longest[i*width+j] = max(longest[(i+1)*width+j], longest[i*width+j+1])
			}
		}
	}
	var out []hunk
	for i, j := 0, 0; i < len(b) || j < len(a); {
		if i < len(b) && j < len(a) && m.equal(b[i], a[j]) {
			i, j = i+1, j+1
			continue
		}
		h := hunk{from: i, start: j}
		for i < len(b) || j < len(a) {
			if i < len(b) && j < len(a) && m.equal(b[i], a[j]) {
				break
			}
			if j == len(a) || i < len(b) && longest[(i+1)*width+j] >= longest[i*width+j+1] {
				i++
			} else {
				j++
			}
		}
		h.to, h.end = i, j
		out = append(out, hunk{from: h.from + lead, to: h.to + lead, start: h.start + lead, end: h.end + lead})
	}
	return out, true
}
