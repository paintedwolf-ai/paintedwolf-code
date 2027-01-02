package docedit

import (
	"regexp"
	"strings"
)

// language is how one format writes values inside brackets.
type language interface {
	// inline renders a value on the current line; lead is the indentation of
	// that line, for collections that take several lines.
	inline(v *Value, lead string, spread bool) (string, error)
	// inlineKey renders a key with its separator.
	inlineKey(m Member) (string, error)
}

// editor composes the new text of one document.
type editor struct {
	source
	lang language
	yaml *yamlWriter
	// asked are comment and style requests to confirm on the written text.
	asked []request
	path  []string
}

// request is metadata the program set on the value at path.
type request struct {
	path []string
	kind string
	want string
	line int
}

func (e *editor) unsayable(kind string, p *place) error {
	return &Unsayable{Kind: kind, Line: e.line(min(p.start, len(e.text)))}
}

func (e *editor) at(step string, f func() (string, error)) (string, error) {
	e.path = append(e.path, step)
	defer func() { e.path = e.path[:len(e.path)-1] }()
	return f()
}

func (e *editor) ask(kind, want string, p *place) {
	e.asked = append(e.asked, request{path: append([]string(nil), e.path...), kind: kind, want: want, line: e.line(p.start)})
}

// plan pairs the children of a collection that is edited in place.
func (e *editor) plan(p *place, was, now *Value) (plan, error) {
	if now.Kind == Mapping {
		return planMembers(was, now), nil
	}
	pairs, ok := planElements(was, now, func(i int) string {
		return e.text[p.entries[i].head:p.entries[i].to]
	})
	if !ok {
		return nil, e.unsayable(ambiguous, p)
	}
	return pairs, nil
}

// inPlace reports whether a collection can keep its brackets or lines while
// its children change.
func inPlace(p *place, was, now *Value) bool {
	return p.shape != opaqueShape && p.shape != scalarShape && now.Kind == was.Kind && now.collection() &&
		len(p.entries) == was.size() && len(p.entries) > 0 && now.size() > 0 && !restyled(was, now)
}

// restyled reports whether a program asked for a collection's other layout.
// Many operations return a new collection without a style; that is no request
// unless the style is all that changed.
func restyled(was, now *Value) bool {
	if (was.Meta.Style == Flow) == (now.Meta.Style == Flow) {
		return false
	}
	plain := *now
	plain.Meta.Style = was.Meta.Style
	return now.Meta.Style == Flow || same(was, &plain)
}

var dateText = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}(?:[Tt ][0-9:.]+(?:[Zz]|[+-][0-9:]+)?)?$`)

// adopt writes new text the way the text it replaces was written: a string
// keeps its quotes, and a date that stood without quotes stays a date.
func (e *editor) adopt(p *place, was, now *Value) *Value {
	if now.Kind != String || p.shape != scalarShape || was.Text == now.Text && was.Kind == now.Kind || now.Meta.Style != AnyStyle || p.start == p.end {
		return now
	}
	out := *now
	if p.kind == Time {
		if now.Stated {
			return now
		}
		if dateText.MatchString(now.Text) {
			out.Kind = Time
		}
		return &out
	}
	switch e.text[p.body] {
	case '"':
		out.Meta.Style = DoubleQuoted
	case '\'':
		out.Meta.Style = SingleQuoted
	case '|':
		out.Meta.Style = Literal
	case '>':
		out.Meta.Style = Folded
	}
	return &out
}

// flow composes a value that stands on its line: a scalar or a bracketed
// collection.
func (e *editor) flow(p *place, was, now *Value) (string, error) {
	if same(was, now) {
		return e.text[p.start:p.end], nil
	}
	if commentsOf(was) != commentsOf(now) {
		return "", e.unsayable("comment", p)
	}
	lead, _ := e.indentation(p.start)
	if p.shape != flowShape || !inPlace(p, was, now) || was.Meta.Tag != now.Meta.Tag || was.Meta.Anchor != now.Meta.Anchor {
		return e.lang.inline(e.adopt(p, was, now), lead, strings.Contains(e.text[p.start:p.end], "\n") || e.spreads(p.start))
	}
	pairs, err := e.plan(p, was, now)
	if err != nil {
		return "", err
	}
	return e.brackets(p, was, now, pairs)
}

// spreads reports whether the member or element that holds offset starts its
// own line below its collection's bracket.
func (e *editor) spreads(offset int) bool {
	from := e.lineStart(offset)
	lead := strings.TrimLeft(e.text[from:offset], " \t")
	return from > 0 && (lead == "" || lead[0] == '"')
}

// comments joins what a node and its key state above, beside and below it.
type comments struct{ head, line, foot string }

func commentsOf(v *Value) comments { return comments{v.Meta.Head, v.Meta.Line, v.Meta.Foot} }

func memberComments(m Member) comments {
	join := func(a, b string) string {
		if a == "" || b == "" {
			return a + b
		}
		return a + "\n" + b
	}
	return comments{
		head: join(m.KeyMeta.Head, m.Value.Meta.Head),
		line: join(m.KeyMeta.Line, m.Value.Meta.Line),
		foot: join(m.KeyMeta.Foot, m.Value.Meta.Foot),
	}
}

func bare(v *Value) *Value {
	out := *v
	out.Meta.Head, out.Meta.Line, out.Meta.Foot = "", "", ""
	return &out
}

func bareMember(m Member) Member {
	m.Value = bare(m.Value)
	m.KeyMeta.Head, m.KeyMeta.Line, m.KeyMeta.Foot = "", "", ""
	return m
}

// commentLines writes comment text with its marker, one line each.
func commentLines(text, lead, newline string) string {
	if text == "" {
		return ""
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			line = "# " + line
		}
		lines[i] = line
	}
	return strings.Join(lines, newline+lead)
}

// NormalComment is one spelling per comment, so a program's text and a
// reader's text compare equal.
func NormalComment(text string) string { return commentLines(text, "", "\n") }
