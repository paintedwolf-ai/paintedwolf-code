package docedit

import (
	"cmp"
	"errors"
	"slices"
	"strconv"
	"strings"
)

// Format names a language this package edits.
type Format string

const (
	JSON Format = "json"
	YAML Format = "yaml"
	TOML Format = "toml"
)

// Document is a parsed text ready to be edited.
type Document struct {
	source
	format Format
	json   []*place
	yaml   []yamlDocument
	toml   *tomlDocument
	values []*Value
	// Quote spells the texts that have to stay recognizable in the file.
	Quote Quoter
}

// Quoter is the one spelling of a text that later readers have to find in the
// file, a quoted string on one line. For any other text it is "".
type Quoter func(text string) (string, error)

// spell keeps the format's own spelling of a text unless that hides it.
func (q Quoter) spell(text, own string) (string, error) {
	if q == nil || strings.Contains(own, text) {
		return own, nil
	}
	quoted, err := q(text)
	if err != nil {
		return "", &Unrepresentable{Detail: err.Error()}
	}
	return cmp.Or(quoted, own), nil
}

// keys refuses a new key that only an escaped spelling could state.
func (q Quoter) keys(v *Value) error {
	if q == nil {
		return nil
	}
	for i := range v.size() {
		m := v.child(i)
		quoted, err := q(m.Key)
		if err != nil || quoted != "" && quoted != `"`+m.Key+`"` {
			return &Unsayable{Kind: "key"}
		}
		if err := q.keys(m.Value); err != nil {
			return err
		}
	}
	return nil
}

// Result is one value a program returned and the document it came from, or a
// negative Input for a value of no document.
type Result struct {
	Value *Value
	Input int
	// Plain is what the program itself returned, when Value was traced back to
	// its source. The text read back is compared with it.
	Plain *Value
}

// Reader reads a text into the values a program is given.
type Reader func(text string) ([]*Value, error)

// OpenJSON reads a JSON document or stream.
func OpenJSON(text string) (*Document, error) {
	places, values, err := readJSON(text)
	if err != nil {
		return nil, err
	}
	return &Document{source: newSource(text), format: JSON, json: places, values: values}, nil
}

// OpenYAML reads a YAML stream whose values the program's own reader found.
func OpenYAML(text string, values []*Value) (*Document, error) {
	docs, err := readYAML(text)
	if err != nil {
		return nil, err
	}
	if len(docs) != len(values) {
		return nil, errYAMLLayout
	}
	for i, d := range docs {
		if err := aligned(d.root, values[i]); err != nil {
			return nil, err
		}
	}
	return &Document{source: newSource(text), format: YAML, yaml: docs, values: values}, nil
}

// OpenTOML reads a TOML document.
func OpenTOML(text string) (*Document, error) {
	doc, err := readTOML(text)
	if err != nil {
		return nil, err
	}
	return &Document{source: newSource(text), format: TOML, toml: doc, values: []*Value{doc.root}}, nil
}

// Unprinted is the first construct that a printer of plain values would drop,
// or nil. Programs that ask for a new layout print the whole document.
func (d *Document) Unprinted() error {
	if d.toml != nil && len(d.toml.unprinted) > 0 {
		return &d.toml.unprinted[0]
	}
	return d.firstYAML("anchor", func(m Member) bool { return m.Value.Meta.Anchor != "" || m.Value.Kind == Alias })
}

// Commented is the first YAML comment, or nil.
func (d *Document) Commented() error {
	return d.firstYAML("comment", func(m Member) bool { return memberComments(m) != comments{} })
}

// firstYAML names the first member or element that holds a construct.
func (d *Document) firstYAML(kind string, holds func(Member) bool) error {
	var find func(*place, Member) *place
	find = func(p *place, m Member) *place {
		if holds(m) {
			return p
		}
		for i := range p.entries {
			if found := find(p.entries[i].value, m.Value.child(i)); found != nil {
				return found
			}
		}
		return nil
	}
	for i, doc := range d.yaml {
		if p := find(doc.root, Member{Value: d.values[i]}); p != nil {
			return &Unsayable{Kind: kind, Line: d.line(p.start)}
		}
	}
	return nil
}

// aligned checks that the places and the values describe one tree.
func aligned(p *place, v *Value) error {
	if v.collection() != (p.shape != scalarShape) || v.collection() && (v.Kind != p.kind || v.size() != len(p.entries)) {
		return errYAMLLayout
	}
	for i := range p.entries {
		if err := aligned(p.entries[i].value, v.child(i).Value); err != nil {
			return err
		}
	}
	return nil
}

// Values are the documents' values, in source order.
func (d *Document) Values() []*Value { return d.values }

// Edit returns the text in which exactly what the program changed is changed.
// was holds the values the program was given, in the representation its
// results use. read is the program's own reader: what it finds in the edited
// text must be what the program returned, or Edit refuses.
func (d *Document) Edit(was []*Value, results []Result, read Reader) (string, error) {
	if len(results) == 0 {
		return "", errors.New("no result to write")
	}
	if d.unchanged(was, results) {
		return d.text, nil
	}
	for _, r := range results {
		if err := d.Quote.keys(r.Value); err != nil {
			return "", err
		}
	}
	e := &editor{source: d.source}
	var text string
	var err error
	switch d.format {
	case JSON:
		w := newJSONWriter(d.source, d.json)
		w.quote, e.lang = d.Quote, w
		text, err = e.jsonStream(d.json, was, results)
	case YAML:
		e.yaml = newYAMLWriter(d.source, d.yaml)
		e.yaml.quote = d.Quote
		e.lang = e.yaml
		text, err = e.yamlStream(d.yaml, was, results)
	default:
		write := tomlWriter{newline: d.newline, quote: d.Quote}
		e.lang = write
		text, err = e.tomlText(d.toml, write, was[0], results[0].Value)
	}
	if err != nil {
		return "", err
	}
	return text, d.confirm(text, results, read, e)
}

func (d *Document) unchanged(was []*Value, results []Result) bool {
	if len(was) != len(results) {
		return false
	}
	for i, r := range results {
		if r.Input != i || !same(was[i], r.Value) {
			return false
		}
	}
	return true
}

// confirm reads the edited text back and compares it with the result.
func (d *Document) confirm(text string, results []Result, read Reader, e *editor) error {
	got, err := read(text)
	if err != nil {
		return &Unsayable{Kind: "value", Line: 1}
	}
	if len(got) != len(results) {
		return &Unsayable{Kind: "document", Line: 1}
	}
	for i, r := range results {
		want, ordered := r.Value, d.format != TOML
		if r.Plain != nil {
			want, ordered = r.Plain, false
		}
		if path, ok := agree(want, got[i], ordered); !ok {
			return &Unsayable{Kind: "value", Line: d.lineOf(r.Input, path)}
		}
	}
	for _, q := range e.asked {
		if !stated(got, q) {
			kind := "comment"
			if q.kind == "style" {
				kind = "style"
			}
			return &Unsayable{Kind: kind, Line: q.line}
		}
	}
	return nil
}

// lineOf is the source line of the deepest place on a path of child indexes.
func (d *Document) lineOf(input int, path []int) int {
	var p *place
	switch {
	case d.format == JSON && input >= 0:
		p = d.json[input]
	case d.format == YAML && input >= 0:
		p = d.yaml[input].root
	default:
		return 0
	}
	for _, i := range path {
		if i >= len(p.entries) {
			break
		}
		p = p.entries[i].value
	}
	return d.line(min(p.start, len(d.text)))
}

func documentStep(i int) string { return "#" + strconv.Itoa(i) }

func stepName(m Member, i int) string {
	if m.KeyKind == Null && m.Key == "" {
		return strconv.Itoa(i)
	}
	return m.Key
}

// stated looks for a request's metadata in the values read back.
func stated(got []*Value, q request) bool {
	at := 0
	path := q.path
	if len(path) > 0 && strings.HasPrefix(path[0], "#") {
		at, _ = strconv.Atoi(path[0][1:])
		path = path[1:]
	}
	if at >= len(got) {
		return false
	}
	m := Member{Value: got[at]}
	for _, step := range path {
		found := false
		for i := range m.Value.size() {
			if c := m.Value.child(i); stepName(c, i) == step {
				m, found = c, true
				break
			}
		}
		if !found {
			return false
		}
	}
	c := memberComments(m)
	switch q.kind {
	case "head":
		return strings.Contains(NormalComment(c.head), NormalComment(q.want)) && (q.want != "" || c.head == "")
	case "line":
		return NormalComment(c.line) == NormalComment(q.want)
	case "foot":
		return NormalComment(c.foot) == NormalComment(q.want)
	}
	return string(rune('0'+m.Value.Meta.Style)) == q.want
}

func sorted(list []int) []int {
	out := slices.Clone(list)
	slices.Sort(out)
	return out
}

// jsonStream composes the values of a JSON stream. A value that leaves takes
// the white space after it along.
func (e *editor) jsonStream(places []*place, was []*Value, results []Result) (string, error) {
	var out strings.Builder
	out.WriteString(e.text[:places[0].start])
	last := len(places) - 1
	for k, r := range results {
		var value string
		var err error
		between := e.newline
		if r.Input < 0 || r.Input > last {
			value, err = e.lang.inline(r.Value, "", false)
		} else {
			value, err = e.flow(places[r.Input], was[r.Input], r.Value)
			if r.Input < last {
				between = e.text[places[r.Input].end:places[r.Input+1].start]
			}
		}
		if err != nil {
			return "", err
		}
		out.WriteString(value)
		if k < len(results)-1 {
			out.WriteString(between)
		}
	}
	out.WriteString(e.text[places[last].end:])
	return out.String(), nil
}
