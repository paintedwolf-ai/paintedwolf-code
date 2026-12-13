package jq

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/itchyny/gojq"
)

// jsonEdit keeps number literals (json.Number), key order, and layout.
type jsonEdit struct {
	docs  []any
	order *keyOrder
	// indent is the source's indentation unit; empty means compact.
	indent string
	// lines is a stream whose documents each sit on one line (JSON Lines).
	lines    bool
	trailing bool
}

func parseJSONEdit(text string) (*jsonEdit, error) {
	source := strings.TrimSpace(text)
	dec := json.NewDecoder(strings.NewReader(source))
	dec.UseNumber()
	edit := &jsonEdit{order: newKeyOrder(), trailing: strings.HasSuffix(text, "\n")}
	multiline := false
	for {
		start := int(dec.InputOffset())
		token, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		value, err := parseJSONToken(dec, token, rootPos, 0, edit.order)
		if err != nil {
			return nil, err
		}
		raw := strings.TrimSpace(source[start:int(dec.InputOffset())])
		if len(edit.docs) == 0 {
			edit.indent = jsonIndentUnit(raw)
		}
		multiline = multiline || strings.ContainsRune(raw, '\n')
		edit.docs = append(edit.docs, value)
	}
	if len(edit.docs) == 0 {
		return nil, errors.New("no JSON value in document")
	}
	edit.lines = len(edit.docs) > 1 && !multiline
	return edit, nil
}

func parseJSONToken(dec *json.Decoder, tok json.Token, pos string, depth int, order *keyOrder) (any, error) {
	delim, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	if depth >= maxDocumentDepth {
		return nil, errDocumentDepthExceeded
	}
	switch delim {
	case '{':
		obj := map[string]any{}
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key, _ := keyTok.(string)
			if _, dup := obj[key]; dup {
				return nil, &errLossy{kind: "duplicate_key"}
			}
			order.note(pos, key)
			token, err := dec.Token()
			if err != nil {
				return nil, err
			}
			v, err := parseJSONToken(dec, token, childPos(pos, key), depth+1, order)
			if err != nil {
				return nil, err
			}
			obj[key] = v
		}
		_, err := dec.Token()
		return obj, err
	case '[':
		arr := []any{}
		for dec.More() {
			token, err := dec.Token()
			if err != nil {
				return nil, err
			}
			v, err := parseJSONToken(dec, token, indexPos(pos, len(arr)), depth+1, order)
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
		}
		_, err := dec.Token()
		return arr, err
	}
	return nil, fmt.Errorf("unexpected delimiter %q", delim)
}

// jsonIndentUnit reads the indentation of the first nested line.
func jsonIndentUnit(raw string) string {
	nl := strings.IndexByte(raw, '\n')
	if nl < 0 {
		return ""
	}
	line := raw[nl+1:]
	n := 0
	for n < len(line) && (line[n] == ' ' || line[n] == '\t') {
		n++
	}
	if n == 0 {
		return ""
	}
	return string(line[:n])
}

func (d *jsonEdit) inputs() []any { return d.docs }

// BudgetExceededError reports that bounded encoding would exceed maxBytes.
type BudgetExceededError struct {
	Limit    int64
	Observed int64
}

func (e *BudgetExceededError) Error() string {
	return fmt.Sprintf("encoded output (%d bytes) exceeds limit (%d bytes)", e.Observed, e.Limit)
}

type boundedBuilder struct {
	b     strings.Builder
	limit int64
	size  int64
}

func (bb *boundedBuilder) reserve(n int64) error {
	if n < 0 {
		return &BudgetExceededError{Limit: bb.limit, Observed: bb.limit + 1}
	}
	if bb.limit > 0 && (n > bb.limit-bb.size) {
		return &BudgetExceededError{Limit: bb.limit, Observed: bb.size + n}
	}
	bb.size += n
	return nil
}

func (bb *boundedBuilder) writeByte(c byte) error {
	if err := bb.reserve(1); err != nil {
		return err
	}
	bb.b.WriteByte(c)
	return nil
}

func (bb *boundedBuilder) writeString(s string) error {
	if err := bb.reserve(int64(len(s))); err != nil {
		return err
	}
	bb.b.WriteString(s)
	return nil
}

func (bb *boundedBuilder) writeBytes(p []byte) error {
	if err := bb.reserve(int64(len(p))); err != nil {
		return err
	}
	bb.b.Write(p)
	return nil
}

func (bb *boundedBuilder) writeRepeat(s string, count int) error {
	if count <= 0 || len(s) == 0 {
		return nil
	}
	unit := int64(len(s))
	if bb.limit > 0 && int64(count) > (bb.limit-bb.size)/unit {
		observed := bb.limit + 1
		if int64(count) <= (1<<62)/unit {
			observed = bb.size + unit*int64(count)
		}
		return &BudgetExceededError{Limit: bb.limit, Observed: observed}
	}
	bb.size += unit * int64(count)
	for range count {
		bb.b.WriteString(s)
	}
	return nil
}

func (d *jsonEdit) encode(results []editValue) (string, error) {
	return d.encodeWithLimit(results, 0)
}

func (d *jsonEdit) encodeWithLimit(results []editValue, maxBytes int64) (string, error) {
	indent := d.indent
	if d.lines {
		indent = ""
	}
	return d.encodeWithIndentLimit(results, indent, maxBytes)
}

func (d *jsonEdit) encodeWithIndent(results []editValue, indent string) (string, error) {
	return d.encodeWithIndentLimit(results, indent, 0)
}

func (d *jsonEdit) encodeWithIndentLimit(results []editValue, indent string, maxBytes int64) (string, error) {
	bb := &boundedBuilder{limit: maxBytes}
	for i, r := range results {
		if i > 0 {
			if err := bb.writeByte('\n'); err != nil {
				return "", err
			}
		}
		var orig any
		if r.input >= 0 && r.input < len(d.docs) {
			orig = d.docs[r.input]
		}
		if err := d.write(bb, r.value, orig, rootPos, indent, 0); err != nil {
			return "", err
		}
	}
	if d.trailing {
		if err := bb.writeByte('\n'); err != nil {
			return "", err
		}
	}
	return bb.b.String(), nil
}

// write renders jq-flavored JSON: no HTML escaping, number literals verbatim.
func (d *jsonEdit) write(b *boundedBuilder, v, orig any, pos, indent string, level int) error {
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 0 {
			return b.writeString("{}")
		}
		origMap, _ := orig.(map[string]any)
		if err := b.writeByte('{'); err != nil {
			return err
		}
		for i, k := range d.order.ordered(pos, t) {
			if i > 0 {
				if err := b.writeByte(','); err != nil {
					return err
				}
			}
			if err := d.newline(b, indent, level+1); err != nil {
				return err
			}
			key, _ := gojq.Marshal(k)
			if err := b.writeBytes(key); err != nil {
				return err
			}
			if err := b.writeByte(':'); err != nil {
				return err
			}
			if indent != "" {
				if err := b.writeByte(' '); err != nil {
					return err
				}
			}
			var childOrig any
			if origMap != nil {
				childOrig = origMap[k]
			}
			if err := d.write(b, t[k], childOrig, childPos(pos, k), indent, level+1); err != nil {
				return err
			}
		}
		if err := d.newline(b, indent, level); err != nil {
			return err
		}
		return b.writeByte('}')
	case []any:
		if len(t) == 0 {
			return b.writeString("[]")
		}
		origArr, _ := orig.([]any)
		if err := b.writeByte('['); err != nil {
			return err
		}
		for i, e := range t {
			if i > 0 {
				if err := b.writeByte(','); err != nil {
					return err
				}
			}
			if err := d.newline(b, indent, level+1); err != nil {
				return err
			}
			var elemOrig any
			if origArr != nil && i < len(origArr) {
				elemOrig = origArr[i]
			}
			if err := d.write(b, e, elemOrig, indexPos(pos, i), indent, level+1); err != nil {
				return err
			}
		}
		if err := d.newline(b, indent, level); err != nil {
			return err
		}
		return b.writeByte(']')
	default:
		if origNum, ok := orig.(json.Number); ok && sameValue(origNum, t) {
			return b.writeString(origNum.String())
		}
		out, err := marshalScalar(t)
		if err != nil {
			return err
		}
		return b.writeBytes(out)
	}
}

func (d *jsonEdit) newline(b *boundedBuilder, indent string, level int) error {
	if indent == "" {
		return nil
	}
	if err := b.writeByte('\n'); err != nil {
		return err
	}
	return b.writeRepeat(indent, level)
}

// marshalScalar encodes one query value; gojq panics on foreign types.
func marshalScalar(v any) (out []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = &errEncode{detail: fmt.Sprint(r)}
		}
	}()
	return gojq.Marshal(v)
}
