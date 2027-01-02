package docedit

import (
	"strings"

	"gopkg.in/yaml.v3"
)

// yamlWriter writes values the document did not hold, laid out like it.
type yamlWriter struct {
	newline string
	unit    int
	// indented is whether a list under a key is indented deeper than the key.
	indented bool
	quote    Quoter
}

func newYAMLWriter(s source, docs []yamlDocument) *yamlWriter {
	w := &yamlWriter{newline: s.newline, indented: true}
	column := func(at int) int { return at - s.lineStart(at) }
	listSeen := false
	var look func(*place)
	look = func(p *place) {
		for _, en := range p.entries {
			if p.shape == blockShape && en.value.shape == blockShape {
				step := column(en.value.start) - column(en.from)
				_, first := s.indentation(en.value.start)
				if first && step > 0 && (w.unit == 0 || step < w.unit) {
					w.unit = step
				}
				if p.kind == Mapping && en.value.kind == Sequence && first && !listSeen {
					listSeen, w.indented = true, step > 0
				}
			}
			look(en.value)
		}
	}
	for _, d := range docs {
		look(d.root)
	}
	if w.unit < 2 || w.unit > 9 {
		w.unit = 2
	}
	return w
}

func (w *yamlWriter) pad(col int) string { return strings.Repeat(" ", col) }

// scalarNode is the parser library's form of a scalar; it decides quoting.
func scalarNode(v *Value) *yaml.Node {
	n := &yaml.Node{Kind: yaml.ScalarNode, Value: v.Text}
	switch v.Kind {
	case Null:
		if n.Value == "" {
			n.Value = "null"
		}
	case String:
		n.Tag = "!!str"
		if v.Meta.Tag != "" {
			n.Tag = v.Meta.Tag // states the type, so the text needs no quotes for it
		}
		switch v.Meta.Style {
		case DoubleQuoted:
			n.Style = yaml.DoubleQuotedStyle
		case SingleQuoted:
			n.Style = yaml.SingleQuotedStyle
		case Literal:
			n.Style = yaml.LiteralStyle
		case Folded:
			n.Style = yaml.FoldedStyle
		default:
		}
	default:
	}
	return n
}

func (w *yamlWriter) encode(n *yaml.Node) (string, error) {
	var b strings.Builder
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(w.unit)
	if err := enc.Encode(n); err != nil {
		return "", &Unrepresentable{Detail: err.Error()}
	}
	if err := enc.Close(); err != nil {
		return "", &Unrepresentable{Detail: err.Error()}
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

func properties(m Meta) string {
	var parts []string
	if m.Anchor != "" {
		parts = append(parts, "&"+m.Anchor)
	}
	if m.Tag != "" {
		parts = append(parts, m.Tag)
	}
	return strings.Join(parts, " ")
}

func withProperties(m Meta, text string) string {
	if p := properties(m); p != "" {
		return strings.TrimSuffix(p+" "+text, " ")
	}
	return text
}

// after writes a value behind a colon or dash whose entry is indented by col.
// It starts with a space or a line break.
func (w *yamlWriter) after(v *Value, col int, dash bool) (string, error) {
	switch {
	case v.collection() && v.size() > 0 && v.Meta.Style != Flow:
		inner := col + w.unit
		props := properties(v.Meta)
		if dash {
			inner = col + 2
		} else if v.Kind == Sequence && !w.indented {
			inner = col
		}
		body, err := w.block(v, inner)
		if err != nil {
			return "", err
		}
		if dash && props == "" && commentsOf(v) == (comments{}) && commentsOf(v.child(0).Value).head == "" && v.child(0).KeyMeta.Head == "" {
			return " " + body, nil
		}
		return prefixed(" ", props) + prefixed(" ", NormalComment(v.Meta.Line)) + w.newline + w.pad(inner) + body, nil
	case v.collection(), v.Kind == Alias:
		text, err := w.inline(v, "", false)
		return " " + text + prefixed(" ", NormalComment(v.Meta.Line)), err
	}
	encoded, err := w.encode(&yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{{Kind: yaml.ScalarNode, Value: "k"}, scalarNode(v)}})
	if err != nil {
		return "", err
	}
	text := strings.TrimPrefix(strings.TrimPrefix(encoded, "k: "), v.Meta.Tag+" ")
	if text, err = w.quote.spell(v.Text, text); err != nil {
		return "", err
	}
	first, rest, several := strings.Cut(text, "\n")
	first += prefixed(" ", NormalComment(v.Meta.Line))
	if several {
		lines := strings.Split(rest, "\n")
		for i, line := range lines {
			if line != "" {
				lines[i] = w.pad(max(col, 0)) + line
			}
		}
		first += w.newline + strings.Join(lines, w.newline)
	}
	return " " + withProperties(v.Meta, first), nil
}

func prefixed(prefix, text string) string {
	if text == "" {
		return ""
	}
	return prefix + text
}

// block writes the entries of a collection at col; the first one starts where
// the caller stands.
func (w *yamlWriter) block(v *Value, col int) (string, error) {
	parts := make([]string, v.size())
	for i := range parts {
		entry, err := w.entry(v.child(i), v.Kind, col)
		if err != nil {
			return "", err
		}
		parts[i] = entry
	}
	return strings.Join(parts, w.newline+w.pad(col)), nil
}

// entry writes one member or element with its comments.
func (w *yamlWriter) entry(m Member, kind Kind, col int) (string, error) {
	c := memberComments(m)
	marker := "-"
	if kind == Mapping {
		key, err := w.key(m)
		if err != nil {
			return "", err
		}
		marker = key + ":"
	}
	plain := bareMember(m)
	plain.Value.Meta.Line = c.line
	text, err := w.after(plain.Value, col, kind == Sequence)
	if err != nil {
		return "", err
	}
	line := w.newline + w.pad(col)
	out := marker + text
	if c.head != "" {
		out = commentLines(c.head, w.pad(col), w.newline) + line + out
	}
	if c.foot != "" {
		out += line + commentLines(c.foot, w.pad(col), w.newline) + w.newline
	}
	return out, nil
}

// key writes a member's key without its colon.
func (w *yamlWriter) key(m Member) (string, error) {
	v := &Value{Kind: m.KeyKind, Text: m.Key, Meta: m.KeyMeta}
	if v.Kind == Alias {
		return "*" + v.Text + " ", nil
	}
	if strings.ContainsAny(m.Key, "\n") || len(m.Key) > 120 {
		v.Meta.Style = DoubleQuoted
	}
	text, err := w.flowScalar(v)
	return withProperties(m.KeyMeta, text), err
}

// flowScalar writes a scalar so that it is safe inside brackets too.
func (w *yamlWriter) flowScalar(v *Value) (string, error) {
	n := scalarNode(v)
	if n.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
		n.Style = yaml.DoubleQuotedStyle
	}
	text, err := w.encode(&yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle, Content: []*yaml.Node{n}})
	if err != nil {
		return "", err
	}
	return w.quote.spell(v.Text, strings.TrimPrefix(strings.TrimSuffix(strings.TrimPrefix(text, "["), "]"), v.Meta.Tag+" "))
}

func (w *yamlWriter) inlineKey(m Member) (string, error) {
	key, err := w.key(m)
	return key + ": ", err
}

func (w *yamlWriter) inline(v *Value, lead string, _ bool) (string, error) {
	if !v.collection() {
		if v.Kind == Alias {
			return "*" + v.Text, nil
		}
		text, err := w.flowScalar(v)
		return withProperties(v.Meta, text), err
	}
	open, closing := "[", "]"
	if v.Kind == Mapping {
		open, closing = "{", "}"
	}
	parts := make([]string, v.size())
	for i := range parts {
		m := v.child(i)
		if memberComments(m) != (comments{}) {
			return "", &Unsayable{Kind: "comment"}
		}
		value, err := w.inline(m.Value, lead, false)
		if err != nil {
			return "", err
		}
		if v.Kind == Mapping {
			key, err := w.inlineKey(m)
			if err != nil {
				return "", err
			}
			value = key + value
		}
		parts[i] = value
	}
	return withProperties(v.Meta, open+strings.Join(parts, ", ")+closing), nil
}

// root writes a whole document's value from the first column.
func (w *yamlWriter) root(v *Value) (string, error) {
	if v.collection() && v.size() > 0 && v.Meta.Style != Flow {
		body, err := w.block(bare(v), 0)
		return prefixedLine(properties(v.Meta), w.newline) + body, err
	}
	text, err := w.after(bare(v), 0, false)
	return strings.TrimPrefix(text, " "), err
}

func prefixedLine(text, newline string) string {
	if text == "" {
		return ""
	}
	return text + newline
}
