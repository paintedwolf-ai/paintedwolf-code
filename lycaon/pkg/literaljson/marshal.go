// Package literaljson encodes JSON with HTML characters left literal. It is
// the encoder for model-visible tool results and for generated wire DTOs'
// MarshalJSON, whose calling encoder applies its own escaping.
package literaljson

import (
	"bytes"
	"encoding/json"
)

// Marshal encodes v as compact JSON with HTML characters literal and no
// trailing newline.
func Marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(buf.Bytes()), nil
}

// MarshalIndent is Marshal with indentation for human-readable tool results.
func MarshalIndent(v any, prefix, indent string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent(prefix, indent)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(buf.Bytes()), nil
}
