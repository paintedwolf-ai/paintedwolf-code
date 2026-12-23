package docedit

import (
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/pelletier/go-toml/v2/unstable"
)

// tomlPath is a list of keys; an element of an array of tables adds a step
// that starts with a zero byte.
type tomlPath []string

func indexStep(i int) string { return "\x00" + strconv.Itoa(i) }

func (p tomlPath) with(step string) tomlPath { return append(slices.Clone(p), step) }

func (p tomlPath) under(prefix tomlPath) bool {
	return len(p) >= len(prefix) && slices.Equal(p[:len(prefix)], prefix)
}

func (p tomlPath) keys() []string {
	var keys []string
	for _, step := range p {
		if step == "" || step[0] != 0 {
			keys = append(keys, step)
		}
	}
	return keys
}

// tomlKeyPart is one part of a written key and the path step it states.
type tomlKeyPart struct{ step, from, to int }

// tomlStatement is one line of a document: a table header, or a key with its
// value.
type tomlStatement struct {
	path   tomlPath
	header bool
	// section is the path of the table the statement stands in.
	section tomlPath
	keys    []tomlKeyPart
	// head begins the comment lines above, from the statement; to ends it with
	// the comment beside it.
	head, from, to int
	value          *place
}

type tomlDocument struct {
	statements []tomlStatement
	root       *Value
	// unprinted are the constructs a printer of plain values drops.
	unprinted []Unsayable
}

type tomlReader struct {
	source
	parser unstable.Parser
	doc    *tomlDocument
	ids    int
}

func readTOML(text string) (*tomlDocument, error) {
	var check map[string]any
	if _, err := toml.Decode(strings.TrimPrefix(text, "\ufeff"), &check); err != nil {
		return nil, err
	}
	r := &tomlReader{source: newSource(text), doc: &tomlDocument{root: &Value{Kind: Mapping, Origin: 1}}, ids: 1}
	r.parser.KeepComments = true
	body := strings.TrimPrefix(text, "\ufeff")
	shift := len(text) - len(body)
	r.parser.Reset([]byte(body))
	var section tomlPath
	for r.parser.NextExpression() {
		node := r.parser.Expression()
		r.note(node, shift)
		if node.Kind == unstable.Comment {
			continue
		}
		s, err := r.statement(node, section, shift)
		if err != nil {
			return nil, err
		}
		if s.header {
			section = s.path
		}
		r.doc.statements = append(r.doc.statements, s)
	}
	return r.doc, r.parser.Error()
}

func (r *tomlReader) statement(node *unstable.Node, section tomlPath, shift int) (tomlStatement, error) {
	s := tomlStatement{section: section, header: node.Kind != unstable.KeyValue}
	target := r.doc.root
	if !s.header {
		s.path = slices.Clone(section)
		target = descend(r.doc.root, section)
	}
	it := node.Key()
	var names []string
	for it.Next() {
		k := it.Node()
		from := int(k.Raw.Offset) + shift
		s.keys = append(s.keys, tomlKeyPart{from: from, to: from + int(k.Raw.Length)})
		names = append(names, string(k.Data))
	}
	last := len(names) - 1
	for i, name := range names {
		s.path = s.path.with(name)
		s.keys[i].step = len(s.path) - 1
		child, ok := target.Member(name)
		if !ok {
			r.ids++
			child = &Value{Kind: Mapping, Origin: r.ids}
			if i == last && node.Kind == unstable.ArrayTable {
				child.Kind = Sequence
			}
			target.Members = append(target.Members, Member{Key: name, KeyKind: String, Value: child})
		}
		if child.Kind == Sequence && s.header {
			if i == last && node.Kind == unstable.ArrayTable {
				r.ids++
				child.Items = append(child.Items, &Value{Kind: Mapping, Origin: r.ids})
			}
			s.path = s.path.with(indexStep(len(child.Items) - 1))
			child = child.Items[len(child.Items)-1]
		}
		target = child
	}
	if len(s.path) > MaxDepth {
		return s, ErrDepth
	}
	s.from = s.keys[0].from
	end := s.keys[last].to
	if s.header {
		s.from = r.lineStart(s.from) + strings.IndexByte(r.text[r.lineStart(s.from):], '[')
	} else {
		at := end + strings.IndexByte(r.text[end:], '=') + 1
		var err error
		if s.value, err = r.value(node.Value(), r.blank(at, ""), len(s.path), target); err != nil {
			return s, err
		}
		end = s.value.end
	}
	floor := 0
	if n := len(r.doc.statements); n > 0 {
		floor = r.doc.statements[n-1].to
	}
	s.head, s.to = r.attached(s.from, floor), r.lineEnd(end)
	target.Meta.Head = NormalComment(r.text[s.head:s.from])
	if _, comment, ok := strings.Cut(r.text[end:s.to], "#"); ok {
		target.Meta.Line = NormalComment("#" + comment)
	}
	return s, nil
}

// note records the comments and dates in a statement.
func (r *tomlReader) note(n *unstable.Node, shift int) {
	kind := ""
	switch n.Kind {
	case unstable.Comment:
		kind = "comment"
	case unstable.LocalDate, unstable.LocalTime, unstable.LocalDateTime, unstable.DateTime:
		kind = "datetime"
	}
	if kind != "" {
		r.doc.unprinted = append(r.doc.unprinted, Unsayable{Kind: kind, Line: r.line(int(n.Raw.Offset) + shift)})
	}
	for it := n.Children(); it.Next(); {
		r.note(it.Node(), shift)
	}
	if next := n.Next(); n.Kind != unstable.Comment && next != nil && next.Kind == unstable.Comment {
		r.note(next, shift)
	}
}

func descend(v *Value, path tomlPath) *Value {
	for _, step := range path {
		if step != "" && step[0] == 0 {
			i, _ := strconv.Atoi(step[1:])
			v = v.Items[i]
		} else {
			v, _ = v.Member(step)
		}
	}
	return v
}

// blank skips white space, line breaks, comments and the given separators.
func (r *tomlReader) blank(at int, separators string) int {
	for at < len(r.text) {
		switch c := r.text[at]; {
		case strings.IndexByte(" \t\r\n"+separators, c) >= 0:
			at++
		case c == '#':
			at = r.nextLine(at)
		default:
			return at
		}
	}
	return at
}

// value builds the place of a value that starts at offset and fills v.
func (r *tomlReader) value(n *unstable.Node, at, depth int, v *Value) (*place, error) {
	if depth > MaxDepth {
		return nil, ErrDepth
	}
	p := &place{start: at, body: at}
	v.Text = string(n.Data)
	switch n.Kind {
	case unstable.Array, unstable.InlineTable:
		v.Text = ""
		return p, r.collection(n, p, v, depth)
	case unstable.String:
		v.Kind = String
	case unstable.Bool:
		v.Kind = Bool
	case unstable.Integer, unstable.Float:
		v.Kind = Number
	default:
		v.Kind = Time
	}
	p.kind, p.end = v.Kind, at+int(n.Raw.Length)
	return p, nil
}

func (r *tomlReader) collection(n *unstable.Node, p *place, v *Value, depth int) error {
	p.shape, v.Kind = flowShape, Sequence
	if n.Kind == unstable.InlineTable {
		v.Kind = Mapping
	}
	p.kind = v.Kind
	at := p.start + 1
	for it := n.Children(); it.Next(); {
		c := it.Node()
		if c.Kind == unstable.Comment {
			continue
		}
		en := entry{from: r.blank(at, ",")}
		en.head = en.from
		r.ids++
		child := &Value{Kind: Mapping, Origin: r.ids}
		begin := en.from
		holder := child
		if v.Kind == Mapping {
			names := tomlNames(c.Key())
			if len(names) > 1 {
				p.shape = opaqueShape
			}
			en.keyEnd = r.keysEnd(en.from, len(names))
			en.mark = r.blank(en.keyEnd, "") + 1
			begin = r.blank(en.mark, "")
			holder = r.nested(v, names, child)
			c = c.Value()
		}
		var err error
		if en.value, err = r.value(c, begin, depth+1, holder); err != nil {
			return err
		}
		en.to = en.value.end
		at = en.to
		p.entries = append(p.entries, en)
		if v.Kind == Sequence {
			v.Items = append(v.Items, child)
		}
	}
	p.end = r.blank(at, ",") + 1
	return nil
}

func tomlNames(it unstable.Iterator) []string {
	var names []string
	for it.Next() {
		names = append(names, string(it.Node().Data))
	}
	return names
}

// nested adds child to an inline table under a possibly dotted key.
func (r *tomlReader) nested(v *Value, names []string, child *Value) *Value {
	for _, name := range names[:len(names)-1] {
		next, ok := v.Member(name)
		if !ok {
			r.ids++
			next = &Value{Kind: Mapping, Origin: r.ids}
			v.Members = append(v.Members, Member{Key: name, KeyKind: String, Value: next})
		}
		v = next
	}
	v.Members = append(v.Members, Member{Key: names[len(names)-1], KeyKind: String, Value: child})
	return child
}

// keysEnd is where a key of count parts ends.
func (r *tomlReader) keysEnd(at, count int) int {
	end := at
	for range count {
		at = r.blank(at, ".")
		if q := r.text[at]; q == '"' || q == '\'' {
			for at++; r.text[at] != q; at++ {
				if q == '"' && r.text[at] == '\\' {
					at++
				}
			}
			at++
		} else {
			for at < len(r.text) && strings.IndexByte(" \t.=", r.text[at]) < 0 {
				at++
			}
		}
		end = at
	}
	return end
}
