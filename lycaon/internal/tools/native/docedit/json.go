package docedit

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

// jsonReader finds the places of a JSON text that encoding/json accepts.
type jsonReader struct {
	text string
	at   int
	ids  int
}

func (r *jsonReader) space() {
	for r.at < len(r.text) && strings.IndexByte(" \t\r\n", r.text[r.at]) >= 0 {
		r.at++
	}
}

// readJSON returns every value of a JSON stream with its places.
func readJSON(text string) ([]*place, []*Value, error) {
	check := json.NewDecoder(strings.NewReader(text))
	for {
		var raw json.RawMessage
		if err := check.Decode(&raw); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, nil, err
		}
	}
	r := &jsonReader{text: text}
	var places []*place
	var values []*Value
	for r.space(); r.at < len(text); r.space() {
		p, v, err := r.value(0)
		if err != nil {
			return nil, nil, err
		}
		places, values = append(places, p), append(values, v)
	}
	if len(places) == 0 {
		return nil, nil, errors.New("no JSON value in document")
	}
	return places, values, nil
}

func (r *jsonReader) value(depth int) (*place, *Value, error) {
	r.ids++
	p, v := &place{start: r.at, body: r.at}, &Value{Origin: r.ids}
	var err error
	switch r.text[r.at] {
	case '{', '[':
		if depth >= MaxDepth {
			return nil, nil, ErrDepth
		}
		err = r.collection(p, v, depth)
	case '"':
		v.Kind = String
		v.Text, err = r.quoted()
	default:
		for r.at < len(r.text) && strings.IndexByte(",]} \t\r\n", r.text[r.at]) < 0 {
			r.at++
		}
		v.Text = r.text[p.start:r.at]
		v.Kind = jsonScalarKind(v.Text)
	}
	p.end, p.kind = r.at, v.Kind
	return p, v, err
}

func jsonScalarKind(text string) Kind {
	switch text {
	case "null":
		return Null
	case "true", "false":
		return Bool
	}
	return Number
}

func (r *jsonReader) quoted() (string, error) {
	start := r.at
	for r.at++; r.text[r.at] != '"'; r.at++ {
		if r.text[r.at] == '\\' {
			r.at++
		}
	}
	r.at++
	var s string
	err := json.Unmarshal([]byte(r.text[start:r.at]), &s)
	return s, err
}

func (r *jsonReader) collection(p *place, v *Value, depth int) error {
	p.shape, v.Kind = flowShape, Sequence
	closing := byte(']')
	if r.text[r.at] == '{' {
		v.Kind, closing = Mapping, '}'
	}
	seen := map[string]bool{}
	r.at++
	for r.space(); r.text[r.at] != closing; r.space() {
		if r.text[r.at] == ',' {
			r.at++
			continue
		}
		at, m := entry{head: r.at, from: r.at}, Member{KeyKind: String}
		if v.Kind == Mapping {
			key, err := r.quoted()
			if err != nil {
				return err
			}
			if seen[key] {
				return &Unsayable{Kind: "duplicate_key", Line: strings.Count(r.text[:at.from], "\n") + 1}
			}
			seen[key], m.Key, at.keyEnd = true, key, r.at
			r.space()
			r.at++
			at.mark = r.at
			r.space()
		}
		child, value, err := r.value(depth + 1)
		if err != nil {
			return err
		}
		at.value, at.to, m.Value = child, child.end, value
		p.entries = append(p.entries, at)
		if v.Kind == Mapping {
			v.Members = append(v.Members, m)
		} else {
			v.Items = append(v.Items, value)
		}
	}
	r.at++
	return nil
}

// jsonWriter writes new values the way the document writes its own.
type jsonWriter struct {
	newline string
	unit    string
	compact bool
	quote   Quoter
}

func newJSONWriter(s source, places []*place) *jsonWriter {
	w := &jsonWriter{newline: s.newline, compact: true}
	var look func(*place)
	look = func(p *place) {
		for i, at := range p.entries {
			between := s.text[p.start+1 : at.from]
			if i > 0 {
				between = s.text[p.entries[i-1].to:at.from]
			}
			if strings.ContainsAny(between, " \t\n") || at.mark > 0 && at.mark < at.value.start {
				w.compact = false
			}
			if lead, first := s.indentation(at.from); first && w.unit == "" && i == 0 {
				outer, _ := s.indentation(p.start)
				w.unit = strings.TrimPrefix(lead, outer)
			}
			look(at.value)
		}
	}
	empty := true
	for _, p := range places {
		empty = empty && len(p.entries) == 0
		look(p)
	}
	if empty {
		w.compact = false
	}
	if w.unit == "" {
		w.unit = "  "
	}
	return w
}

// separators writes the line separators the encoder escaped as themselves. An
// escaped backslash is taken whole, so the letters after it are no escape.
var separators = strings.NewReplacer(`\\`, `\\`, `\u2028`, "\u2028", `\u2029`, "\u2029")

func jsonString(s string) (string, error) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return "", err
	}
	return separators.Replace(strings.TrimSuffix(b.String(), "\n")), nil
}

func (w *jsonWriter) inlineKey(m Member) (string, error) {
	key, err := jsonString(m.Key)
	if w.compact {
		return key + ":", err
	}
	return key + ": ", err
}

func (w *jsonWriter) scalar(v *Value) (string, error) {
	if v.Meta != (Meta{Style: v.Meta.Style}) {
		return "", &Unrepresentable{Detail: "JSON has no comments, tags, anchors or styles"}
	}
	switch v.Kind {
	case Null:
		return "null", nil
	case Bool:
		return strings.ToLower(v.Text), nil
	case Number:
		return jsonNumber(v.Text)
	case String, Time:
		if !utf8.ValidString(v.Text) {
			return jsonString(strings.ToValidUTF8(v.Text, "\ufffd"))
		}
		text, err := jsonString(v.Text)
		if err != nil {
			return "", err
		}
		return w.quote.spell(v.Text, text)
	default:
		return "", &Unrepresentable{Detail: "JSON has no aliases"}
	}
}

// jsonNumber keeps a literal JSON accepts and converts only one it has no
// spelling for, such as a hexadecimal integer.
func jsonNumber(text string) (string, error) {
	if json.Valid([]byte(text)) {
		return text, nil
	}
	if plain, ok := DecimalText(text); ok && json.Valid([]byte(plain)) {
		return plain, nil
	}
	return "", &Unrepresentable{Detail: "JSON has no spelling for " + text}
}

func (w *jsonWriter) inline(v *Value, lead string, spread bool) (string, error) {
	if !v.collection() {
		return w.scalar(v)
	}
	if v.Meta != (Meta{Style: v.Meta.Style}) {
		return "", &Unrepresentable{Detail: "JSON has no comments, tags, anchors or styles"}
	}
	open, closing := "[", "]"
	if v.Kind == Mapping {
		open, closing = "{", "}"
	}
	if v.size() == 0 {
		return open + closing, nil
	}
	spread = spread && !w.compact
	parts := make([]string, v.size())
	for i := range parts {
		m := v.child(i)
		value, err := w.inline(m.Value, lead+w.unit, spread)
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
	switch {
	case spread:
		inner := w.newline + lead + w.unit
		return open + inner + strings.Join(parts, ","+inner) + w.newline + lead + closing, nil
	case w.compact:
		return open + strings.Join(parts, ",") + closing, nil
	}
	return open + strings.Join(parts, ", ") + closing, nil
}

// ErrLimit reports an encoding that would exceed its byte limit.
type ErrLimit struct{ Limit, Observed int64 }

func (e *ErrLimit) Error() string {
	return "encoded output exceeds the byte limit"
}

// ReindentJSON lays a JSON stream out again with one indentation unit, or on
// one line when unit is empty. Literals keep their text. Nothing is allocated
// past limit bytes; zero is no limit.
func ReindentJSON(text, unit string, limit int64) (string, error) {
	places, _, err := readJSON(text)
	if err != nil {
		return "", err
	}
	w := &layout{text: text, unit: unit, limit: limit}
	for i, p := range places {
		if i > 0 {
			w.add("\n", 1)
		}
		w.place(p, 0)
	}
	if strings.HasSuffix(text, "\n") {
		w.add("\n", 1)
	}
	if w.err != nil {
		return "", w.err
	}
	return w.out.String(), nil
}

type layout struct {
	text, unit string
	out        strings.Builder
	limit      int64
	err        error
}

func (w *layout) add(s string, count int) {
	if w.err != nil || s == "" || count == 0 {
		return
	}
	if size := int64(w.out.Len()) + int64(len(s))*int64(count); w.limit > 0 && size > w.limit {
		w.err = &ErrLimit{Limit: w.limit, Observed: size}
		return
	}
	for range count {
		w.out.WriteString(s)
	}
}

func (w *layout) line(level int) {
	if w.unit != "" {
		w.add("\n", 1)
		w.add(w.unit, level)
	}
}

func (w *layout) place(p *place, level int) {
	if p.shape == scalarShape {
		w.add(w.text[p.start:p.end], 1)
		return
	}
	w.add(w.text[p.start:p.start+1], 1)
	for i, en := range p.entries {
		if i > 0 {
			w.add(",", 1)
		}
		w.line(level + 1)
		if p.kind == Mapping {
			w.add(w.text[en.from:en.keyEnd]+":", 1)
			if w.unit != "" {
				w.add(" ", 1)
			}
		}
		w.place(en.value, level+1)
	}
	if len(p.entries) > 0 {
		w.line(level)
	}
	w.add(w.text[p.end-1:p.end], 1)
}
