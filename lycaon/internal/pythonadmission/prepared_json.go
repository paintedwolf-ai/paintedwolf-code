package pythonadmission

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

type preparedJSON struct {
	decoder                     *json.Decoder
	valueRef, keyRef, duplicate bool
}

// A duplicate member makes the document opaque, even when a different
// occurrence of that name would otherwise have been a valid sink.
func requestJSON(body []byte) (any, bool, string) {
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
	if p.keyRef {
		return nil, false, "json_key"
	}
	return doc, p.valueRef, ""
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
