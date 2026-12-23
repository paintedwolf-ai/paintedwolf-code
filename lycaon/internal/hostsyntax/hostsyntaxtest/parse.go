package hostsyntaxtest

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/hostsyntax"
)

// Placeholder is a value slot written <description> that the reader fills.
type Placeholder string

// ParsedCall is a tool call read back from copy.
type ParsedCall struct {
	Tool    string
	Args    map[string]any
	Partial bool
}

// ParseToolCall reads one call written in the grammar NewToolCall emits,
// with or without its backticks: tool(path=value, ...), where a value is a
// quoted string, number, true, false, null, array or object, and a trailing …
// marks a partial call. Copy may also put a <placeholder> where a value goes.
// Dotted paths come back as nested objects.
func ParseToolCall(text string) (ParsedCall, error) {
	text = strings.TrimSuffix(strings.TrimPrefix(text, "`"), "`")
	open := strings.IndexByte(text, '(')
	if open <= 0 || !strings.HasSuffix(text, ")") || !hostsyntax.IsArgKey(text[:open]) {
		return ParsedCall{}, fmt.Errorf("not tool(arguments): %q", text)
	}
	p := &callParser{src: text[open+1 : len(text)-1]}
	call := ParsedCall{Tool: text[:open], Args: map[string]any{}}
	for p.skipSpace(); !p.done(); {
		if call.Partial {
			return ParsedCall{}, p.errorf("… must be the last argument")
		}
		if p.consume("…") {
			call.Partial = true
		} else if err := p.argument(call.Args); err != nil {
			return ParsedCall{}, err
		}
		p.skipSpace()
		if p.done() {
			break
		}
		if !p.consume(",") {
			return ParsedCall{}, p.errorf("expected , between arguments")
		}
		if p.skipSpace(); p.done() {
			return ParsedCall{}, p.errorf("trailing ,")
		}
	}
	return call, nil
}

// CallsTo returns the arguments of every complete backticked call to tool in
// text, decoded as a tool receives them.
func CallsTo(text, tool string) ([]map[string]any, error) {
	var calls []map[string]any
	for _, span := range regexp.MustCompile("`"+regexp.QuoteMeta(tool)+"\\([^`]*\\)`").FindAllString(text, -1) {
		call, err := ParseToolCall(span)
		if err != nil {
			return nil, err
		}
		if call.Partial {
			continue
		}
		raw, err := json.Marshal(call.Args)
		if err != nil {
			return nil, err
		}
		var args map[string]any
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		calls = append(calls, args)
	}
	return calls, nil
}

type callParser struct {
	src string
	pos int
}

func (p *callParser) done() bool { return p.pos >= len(p.src) }

func (p *callParser) errorf(format string, args ...any) error {
	return fmt.Errorf("at %d of %q: %s", p.pos, p.src, fmt.Sprintf(format, args...))
}

func (p *callParser) skipSpace() {
	for !p.done() && (p.src[p.pos] == ' ' || p.src[p.pos] == '\t') {
		p.pos++
	}
}

func (p *callParser) consume(token string) bool {
	if strings.HasPrefix(p.src[p.pos:], token) {
		p.pos += len(token)
		return true
	}
	return false
}

func (p *callParser) argument(args map[string]any) error {
	keys, err := p.argumentName()
	if err != nil {
		return err
	}
	path := strings.Join(keys, ".")
	p.skipSpace()
	value, err := p.value()
	if err != nil {
		return err
	}
	target := args
	for _, key := range keys[:len(keys)-1] {
		next, ok := target[key].(map[string]any)
		if !ok {
			if _, taken := target[key]; taken {
				return p.errorf("argument %q repeats a set path", path)
			}
			next = map[string]any{}
			target[key] = next
		}
		target = next
	}
	last := keys[len(keys)-1]
	if _, taken := target[last]; taken {
		return p.errorf("argument %q is set twice", path)
	}
	target[last] = value
	return nil
}

// argumentName reads name(.name)* and the = after it.
func (p *callParser) argumentName() ([]string, error) {
	start := p.pos
	var keys []string
	for {
		segment := p.pos
		for !p.done() && strings.IndexByte("=.", p.src[p.pos]) < 0 {
			p.pos++
		}
		keys = append(keys, p.src[segment:p.pos])
		if !p.consume(".") {
			break
		}
	}
	keys[len(keys)-1] = strings.TrimRight(keys[len(keys)-1], " \t")
	path := strings.TrimSpace(p.src[start:p.pos])
	if !p.consume("=") {
		return nil, p.errorf("argument %q has no =value", path)
	}
	for _, key := range keys {
		if !hostsyntax.IsArgKey(key) {
			return nil, p.errorf("argument name %q is not a dotted identifier path", path)
		}
	}
	return keys, nil
}

func (p *callParser) value() (any, error) {
	if p.done() {
		return nil, p.errorf("missing value")
	}
	switch p.src[p.pos] {
	case '"':
		return p.quoted()
	case '<':
		end := strings.IndexByte(p.src[p.pos:], '>')
		if end < 2 {
			return nil, p.errorf("unterminated placeholder")
		}
		slot := p.src[p.pos+1 : p.pos+end]
		p.pos += end + 1
		return Placeholder(slot), nil
	case '[':
		return p.array()
	case '{':
		return p.object()
	default:
		return p.scalar()
	}
}

func (p *callParser) quoted() (string, error) {
	for end := p.pos + 1; end < len(p.src); end++ {
		switch p.src[end] {
		case '\\':
			end++
		case '"':
			s, err := strconv.Unquote(p.src[p.pos : end+1])
			if err != nil {
				return "", p.errorf("bad string: %v", err)
			}
			p.pos = end + 1
			return s, nil
		}
	}
	return "", p.errorf("unterminated string")
}

func (p *callParser) array() ([]any, error) {
	p.pos++
	out := []any{}
	for p.skipSpace(); !p.consume("]"); p.skipSpace() {
		if len(out) > 0 && !p.consume(",") {
			return nil, p.errorf("expected , or ] in array")
		}
		p.skipSpace()
		item, err := p.value()
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

func (p *callParser) object() (map[string]any, error) {
	p.pos++
	out := map[string]any{}
	for p.skipSpace(); !p.consume("}"); p.skipSpace() {
		if len(out) > 0 && !p.consume(",") {
			return nil, p.errorf("expected , or } in object")
		}
		p.skipSpace()
		if p.done() || p.src[p.pos] != '"' {
			return nil, p.errorf("object key must be a quoted string")
		}
		key, err := p.quoted()
		if err != nil {
			return nil, err
		}
		p.skipSpace()
		if !p.consume(":") {
			return nil, p.errorf("expected : after object key")
		}
		p.skipSpace()
		item, err := p.value()
		if err != nil {
			return nil, err
		}
		out[key] = item
	}
	return out, nil
}

func (p *callParser) scalar() (any, error) {
	start := p.pos
	for !p.done() && !strings.ContainsRune(",]} \t", rune(p.src[p.pos])) {
		_, size := utf8.DecodeRuneInString(p.src[p.pos:])
		p.pos += size
	}
	word := p.src[start:p.pos]
	switch word {
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "null":
		return nil, nil
	}
	var n json.Number
	if json.Unmarshal([]byte(word), &n) == nil {
		return n, nil
	}
	p.pos = start
	return nil, p.errorf("value %q is not a quoted string, number, true, false, null, array, object or <placeholder>", word)
}
