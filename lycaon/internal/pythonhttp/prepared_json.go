package pythonhttp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

type preparedJSON struct {
	decoder                     *json.Decoder
	valueRef, keyRef, duplicate bool
}

// A duplicate member makes the document opaque, even when a different
// occurrence of that name would otherwise have been a valid sink.
func requestJSON(body []byte) (any, bool, string) {
	// Valid uses the standard library's iterative scanner and 10,000-level
	// limit before we construct the recursive representation.
	literal := secretmatch.ContainsReferenceToken(string(body))
	if !literal && !bytes.Contains(body, []byte(`\u`)) {
		return nil, false, ""
	}
	if !json.Valid(body) {
		if literal {
			return nil, false, "body"
		}
		return nil, false, ""
	}
	if !literal && !escapedJSONReference(body) {
		return nil, false, ""
	}
	p := preparedJSON{decoder: json.NewDecoder(bytes.NewReader(body))}
	p.decoder.UseNumber()
	doc, err := p.value()
	_, end := p.decoder.Token()
	if err != nil || end != io.EOF || p.duplicate {
		if p.valueRef || p.keyRef || secretmatch.ContainsReferenceToken(string(body)) {
			return nil, false, "body"
		}
		return nil, false, ""
	}
	if (p.keyRef || p.valueRef) && !pairedSurrogates(body) {
		return nil, false, "body"
	}
	if p.keyRef {
		return nil, false, "json_key"
	}
	return doc, p.valueRef, ""
}

// The document is valid JSON. Only Unicode escapes can contribute ASCII
// reference characters that are absent from the raw token. Decode one string
// at a time, leaving arrays, objects and numeric tokens unmaterialized.
func escapedJSONReference(body []byte) bool {
	for {
		start := bytes.IndexByte(body, '"')
		if start < 0 {
			return false
		}
		end := start + 1
		escaped := false
		for body[end] != '"' {
			if body[end] == '\\' {
				end++
				escaped = escaped || body[end] == 'u'
			}
			end++
		}
		if escaped {
			var decoded string
			if json.Unmarshal(body[start:end+1], &decoded) == nil && secretmatch.ContainsReferenceToken(decoded) {
				return true
			}
		}
		body = body[end+1:]
	}
}

func (p *preparedJSON) value() (any, error) {
	tok, err := p.decoder.Token()
	if err != nil {
		return nil, err
	}
	switch v := tok.(type) {
	case json.Delim:
		var result any
		switch v {
		case '{':
			m := map[string]any{}
			for p.decoder.More() {
				keyTok, err := p.decoder.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, errors.New("invalid JSON key")
				}
				if _, exists := m[key]; exists {
					p.duplicate = true
				}
				p.keyRef = p.keyRef || secretmatch.ContainsReferenceToken(key)
				m[key], err = p.value()
				if err != nil {
					return nil, err
				}
			}
			result = m
		case '[':
			a := []any{}
			for p.decoder.More() {
				element, err := p.value()
				if err != nil {
					return nil, err
				}
				a = append(a, element)
			}
			result = a
		default:
			return nil, errors.New("unexpected JSON delimiter")
		}
		_, err = p.decoder.Token()
		return result, err
	case string:
		p.valueRef = p.valueRef || secretmatch.ContainsReferenceToken(v)
	}
	return tok, nil
}

// The JSON encoder cannot preserve a lone UTF-16 surrogate. The input has
// already passed json.Valid, so each backslash introduces a complete escape.
func pairedSurrogates(body []byte) bool {
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' {
			continue
		}
		i++
		if body[i] != 'u' {
			continue
		}
		code, _ := strconv.ParseUint(string(body[i+1:i+5]), 16, 16)
		i += 4
		if code < 0xd800 || code > 0xdfff {
			continue
		}
		if code > 0xdbff || i+6 >= len(body) || body[i+1] != '\\' || body[i+2] != 'u' {
			return false
		}
		next, _ := strconv.ParseUint(string(body[i+3:i+7]), 16, 16)
		if next < 0xdc00 || next > 0xdfff {
			return false
		}
		i += 6
	}
	return true
}
