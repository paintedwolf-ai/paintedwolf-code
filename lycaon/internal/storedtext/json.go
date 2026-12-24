package storedtext

import (
	"bytes"
	"encoding/json"
	"strings"
)

// ScreenJSON screens every string and object key of a JSON document. All other
// bytes stay as they are, so number forms, key order and spacing survive.
func ScreenJSON(raw string, redact func(string) string) string {
	var out strings.Builder
	copied := 0
	for i := 0; i < len(raw); i++ {
		if raw[i] != '"' {
			continue
		}
		end := literalEnd(raw, i)
		var text string
		if json.Unmarshal([]byte(raw[i:end]), &text) == nil {
			if screened := redact(text); screened != text {
				out.WriteString(raw[copied:i])
				out.WriteString(quote(screened))
				copied = end
			}
		}
		i = end - 1
	}
	if copied == 0 {
		return raw
	}
	out.WriteString(raw[copied:])
	return out.String()
}

// literalEnd returns the offset after the string literal that opens at start.
func literalEnd(raw string, start int) int {
	for i := start + 1; i < len(raw); i++ {
		switch raw[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return len(raw)
}

func quote(text string) string {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(text) //nolint:errchkjson // A string always encodes.
	return strings.TrimSuffix(buffer.String(), "\n")
}
