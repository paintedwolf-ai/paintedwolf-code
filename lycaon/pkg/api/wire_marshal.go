package api

import (
	"bytes"
	"encoding/json"
)

// marshalWireValue encodes a generated DTO's wire form for its MarshalJSON.
// It leaves HTML characters literal: the encoder that called MarshalJSON
// escapes the result by its own setting, so callers that disable escaping
// keep literal output.
func marshalWireValue(v any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
