package httpaction

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
)

// encodeStructuredBody serializes fields after substitution so each value is
// escaped in the grammar of its destination.
func encodeStructuredBody(kind string, value any) ([]byte, string, error) {
	if kind == "body_json" {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(value); err != nil {
			return nil, "", err
		}
		return bytes.TrimSuffix(b.Bytes(), []byte{'\n'}), "application/json", nil
	}
	fields, ok := value.([]any)
	if !ok {
		return nil, "", errors.New("body_form must contain ordered name/value pairs")
	}
	var b strings.Builder
	for i, field := range fields {
		pair, _ := field.(map[string]any)
		name, nameOK := pair["name"].(string)
		text, valueOK := pair["value"].(string)
		if !nameOK || !valueOK {
			return nil, "", errors.New("body_form requires a string name and value")
		}
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(name))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(text))
		if b.Len() > maxRequestBody {
			return nil, "", errors.New("encoded form exceeds the request body limit")
		}
	}
	return []byte(b.String()), "application/x-www-form-urlencoded", nil
}
