package docedit

import (
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

var (
	yamlVersion   = regexp.MustCompile(`(?m)^%YAML[ \t]+1\.[0-9]`)
	yamlSeparator = regexp.MustCompile(`(?m)^---(?:[ \t\r\n]|$)`)
	yamlTerminate = regexp.MustCompile(`(?m)^\.\.\.(?:[ \t\r\n]|$)`)
)

// yamlReader completes the start positions of parsed nodes to byte ranges.
type yamlReader struct {
	source
	lines []int
}

// yamlDocument is one document of a stream and the text that belongs to it.
type yamlDocument struct {
	from, to int
	root     *place
}

func readYAML(text string) (docs []yamlDocument, err error) {
	r := &yamlReader{source: newSource(text), lines: yamlLines(text)}
	// The parser knows only version 1.1; the version changes no position.
	parsed := yamlVersion.ReplaceAllStringFunc(text, func(s string) string { return s[:len(s)-1] + "1" })
	dec := yaml.NewDecoder(strings.NewReader(parsed))
	for {
		var node yaml.Node
		if err := dec.Decode(&node); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, err
		}
		root := &place{start: len(text), body: len(text), end: len(text)}
		if len(node.Content) > 0 {
			if root, err = r.place(node.Content[0], -1, 0); err != nil {
				return nil, err
			}
		}
		docs = append(docs, yamlDocument{root: root, to: len(text)})
		if last := len(docs) - 1; last > 0 {
			docs[last].from = r.boundary(docs[last-1].root.end, root.start)
			docs[last-1].to = docs[last].from
		}
	}
	if len(docs) == 0 {
		docs = []yamlDocument{{to: len(text), root: &place{start: len(text), body: len(text), end: len(text)}}}
	}
	return docs, nil
}

// yamlLines lists where each line starts, by the breaks YAML 1.1 counts.
func yamlLines(text string) []int {
	at := len(text) - len(strings.TrimPrefix(text, "\ufeff"))
	lines := []int{at}
	for at < len(text) {
		c, n := utf8.DecodeRuneInString(text[at:])
		at += n
		switch c {
		case '\r':
			if at < len(text) && text[at] == '\n' {
				at++
			}
			lines = append(lines, at)
		case '\n', '\u0085', '\u2028', '\u2029':
			lines = append(lines, at)
		}
	}
	return lines
}

// boundary is where the text of the document that starts at next begins.
func (r *yamlReader) boundary(end, next int) int {
	between := r.text[:next]
	if at := yamlSeparator.FindAllStringIndex(between, -1); len(at) > 0 && at[len(at)-1][0] >= end {
		return at[len(at)-1][0]
	}
	if at := yamlTerminate.FindAllStringIndex(between, -1); len(at) > 0 && at[len(at)-1][0] >= end {
		return r.nextLine(at[len(at)-1][0])
	}
	return next
}

// errYAMLLayout reports text whose places could not be established.
var errYAMLLayout = &Unsayable{Kind: "layout"}

func (r *yamlReader) offset(n *yaml.Node) (int, error) {
	if n.Line < 1 || n.Line > len(r.lines) {
		return 0, errYAMLLayout
	}
	at := r.lines[n.Line-1]
	for range n.Column - 1 {
		if at >= len(r.text) {
			return 0, errYAMLLayout
		}
		_, w := utf8.DecodeRuneInString(r.text[at:])
		at += w
	}
	return at, nil
}

// blank skips white space, line breaks and comments.
func (r *yamlReader) blank(at int) int {
	for at < len(r.text) {
		switch r.text[at] {
		case ' ', '\t', '\r', '\n':
			at++
		case '#':
			at = r.nextLine(at)
		default:
			return at
		}
	}
	return at
}

// properties skips the tag and anchor at offset.
func (r *yamlReader) properties(at int) (end, body int) {
	end, body = at, at
	for body < len(r.text) && (r.text[body] == '&' || r.text[body] == '!') {
		end = body
		for end < len(r.text) && strings.IndexByte(" \t\r\n,[]{}", r.text[end]) < 0 {
			end++
		}
		body = r.blank(end)
	}
	return end, body
}

// place builds the place of a node whose parent is indented by col.
func (r *yamlReader) place(n *yaml.Node, col, depth int) (*place, error) {
	if depth > MaxDepth {
		return nil, ErrDepth
	}
	start, err := r.offset(n)
	if err != nil {
		return nil, err
	}
	p := &place{start: start, body: start, end: start}
	propsEnd := start
	if n.Kind != yaml.AliasNode && (n.Anchor != "" || n.Style&yaml.TaggedStyle != 0) {
		propsEnd, p.body = r.properties(start)
	}
	switch n.Kind {
	case yaml.MappingNode, yaml.SequenceNode:
		p.kind = Sequence
		if n.Kind == yaml.MappingNode {
			p.kind = Mapping
		}
		if n.Style&yaml.FlowStyle != 0 {
			return p, r.flowCollection(p, n, col, depth)
		}
		p.shape, p.propsFrom, p.propsTo = blockShape, start, propsEnd
		return p, r.blockCollection(p, n, depth)
	case yaml.AliasNode:
		p.kind, p.end = Alias, start+1+len(n.Value)
	default:
		p.kind = String
		if n.ShortTag() == "!!timestamp" {
			p.kind = Time
		}
		p.end, err = r.scalarEnd(n, p.body, propsEnd, col)
	}
	return p, err
}

func (r *yamlReader) scalarEnd(n *yaml.Node, body, propsEnd, col int) (int, error) {
	switch {
	case n.Style&yaml.DoubleQuotedStyle != 0:
		return r.quoteEnd(body, '"')
	case n.Style&yaml.SingleQuotedStyle != 0:
		return r.quoteEnd(body, '\'')
	case n.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0:
		return r.blockScalarEnd(body, col), nil
	case n.Value == "":
		return propsEnd, nil
	}
	return r.plainEnd(n.Value, body)
}

func (r *yamlReader) quoteEnd(at int, quote byte) (int, error) {
	if at >= len(r.text) || r.text[at] != quote {
		return 0, errYAMLLayout
	}
	for at++; at < len(r.text); at++ {
		switch {
		case r.text[at] == '\\' && quote == '"':
			at++
		case r.text[at] == quote && quote == '\'' && at+1 < len(r.text) && r.text[at+1] == quote:
			at++
		case r.text[at] == quote:
			return at + 1, nil
		}
	}
	return 0, errYAMLLayout
}

// plainEnd follows a plain scalar's value through the text. Only line folding
// makes the two differ, and it stands for white space on both sides.
func (r *yamlReader) plainEnd(value string, at int) (int, error) {
	for i := 0; i < len(value); {
		if at < len(r.text) && r.text[at] == value[i] && value[i] != '\n' {
			if value[i] != ' ' || !r.folds(at) {
				at, i = at+1, i+1
				continue
			}
		}
		if value[i] != ' ' && value[i] != '\n' {
			return 0, errYAMLLayout
		}
		for i < len(value) && value[i] == '\n' {
			i++
		}
		if i < len(value) && value[i] == ' ' {
			i++
		}
		next := at + len(r.text[at:]) - len(strings.TrimLeft(r.text[at:], " \t\r\n"))
		if next == at {
			return 0, errYAMLLayout
		}
		at = next
	}
	return at, nil
}

// folds reports whether the white space at offset runs into a line break.
func (r *yamlReader) folds(at int) bool {
	rest := strings.TrimLeft(r.text[at:], " \t")
	return rest == "" || rest[0] == '\n' || rest[0] == '\r'
}

func (r *yamlReader) blockScalarEnd(at, col int) int {
	end := r.lineEnd(at)
	header := strings.TrimLeft(r.text[at:end], "|>")
	keep, content := false, 0
	for _, c := range header {
		if c == '+' {
			keep = true
		} else if c >= '1' && c <= '9' {
			content = max(col, 0) + int(c-'0')
		} else if c != '-' {
			break
		}
	}
	for next := r.nextLine(end); next < len(r.text); next = r.nextLine(next) {
		stop := r.lineEnd(next)
		body := strings.TrimLeft(r.text[next:stop], " ")
		if body == "" {
			if keep {
				end = stop
			}
			continue
		}
		width := stop - next - len(body)
		if content == 0 {
			content = max(width, col+1, 0)
		}
		if width < content || width == 0 && (yamlSeparator.MatchString(body) || yamlTerminate.MatchString(body)) {
			break
		}
		end = stop
	}
	return end
}

func (r *yamlReader) flowCollection(p *place, n *yaml.Node, col, depth int) error {
	p.shape = flowShape
	bracketed := p.body < len(r.text) && (r.text[p.body] == '[' || r.text[p.body] == '{')
	if !bracketed {
		p.shape = opaqueShape
	}
	at := p.body
	step := 1
	if p.kind == Mapping {
		step = 2
	}
	for i := 0; i < len(n.Content); i += step {
		first, err := r.place(n.Content[i], col, depth+1)
		if err != nil {
			return err
		}
		en := entry{head: first.start, from: first.start, mark: first.start, value: first}
		if p.kind == Mapping {
			if en.value, err = r.place(n.Content[i+1], col, depth+1); err != nil {
				return err
			}
			en.keyEnd = first.end
			colon := r.blank(first.end)
			en.explicit = r.text[at:first.start] != strings.ReplaceAll(r.text[at:first.start], "?", "") ||
				colon >= len(r.text) || r.text[colon] != ':' || en.value.start <= colon
			en.mark = min(colon+1, len(r.text))
		}
		en.to = max(en.value.end, first.end)
		at = en.to
		p.entries = append(p.entries, en)
	}
	p.end = at
	if bracketed {
		if len(p.entries) == 0 {
			at++
		}
		for at = r.blank(at); at < len(r.text) && (r.text[at] == ',' || r.text[at] == ':'); {
			at = r.blank(at + 1)
		}
		if at >= len(r.text) || r.text[at] != ']' && r.text[at] != '}' {
			return errYAMLLayout
		}
		p.end = at + 1
	}
	return nil
}

func (r *yamlReader) blockCollection(p *place, n *yaml.Node, depth int) error {
	at := p.body
	step := 1
	if p.kind == Mapping {
		step = 2
	}
	for i := 0; i < len(n.Content); i += step {
		var en entry
		var err error
		if p.kind == Mapping {
			en, err = r.blockMember(n.Content[i], n.Content[i+1], depth)
		} else {
			en, err = r.blockElement(at, n.Content[i], depth)
		}
		if err != nil {
			return err
		}
		en.head = en.from
		if i > 0 {
			en.head = r.attached(en.from, p.end)
		}
		en.to = r.entryEnd(en)
		at, p.end = en.to, en.to
		p.entries = append(p.entries, en)
	}
	if len(p.entries) == 0 {
		return errYAMLLayout
	}
	p.start = p.entries[0].from
	return nil
}

func (r *yamlReader) column(at int) int { return at - r.lineStart(at) }

func (r *yamlReader) blockMember(key, value *yaml.Node, depth int) (entry, error) {
	k, err := r.place(key, -1, depth+1)
	if err != nil {
		return entry{}, err
	}
	en := entry{from: k.start, keyEnd: k.end}
	colon := k.end + len(r.text[k.end:]) - len(strings.TrimLeft(r.text[k.end:], " \t"))
	before := strings.TrimRight(r.text[r.lineStart(k.start):k.start], " \t")
	if colon >= len(r.text) || r.text[colon] != ':' || strings.HasSuffix(before, "?") {
		en.explicit = true
		colon = k.end
	}
	en.mark = min(colon+1, len(r.text))
	en.value, err = r.place(value, r.column(k.start), depth+1)
	return en, err
}

func (r *yamlReader) blockElement(at int, value *yaml.Node, depth int) (entry, error) {
	dash := r.blank(at)
	if dash >= len(r.text) || r.text[dash] != '-' {
		return entry{}, errYAMLLayout
	}
	v, err := r.place(value, r.column(dash), depth+1)
	return entry{from: dash, mark: dash + 1, keyEnd: dash + 1, value: v}, err
}

// entryEnd includes the comment beside an entry and the comment lines below
// it that are indented deeper than the entry.
func (r *yamlReader) entryEnd(en entry) int {
	end := max(en.value.end, en.mark)
	if en.value.shape != blockShape {
		end = r.lineEnd(end)
	}
	col := r.column(en.from)
	for at := r.nextLine(end); at < len(r.text); at = r.nextLine(at) {
		body := strings.TrimLeft(r.text[at:r.lineEnd(at)], " \t")
		if body == "" {
			continue
		}
		if body[0] != '#' || r.lineEnd(at)-len(body)-at <= col {
			break
		}
		end = r.lineEnd(at)
	}
	return end
}
