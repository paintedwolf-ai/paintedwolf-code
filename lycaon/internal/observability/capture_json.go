package observability

import (
	"encoding/json"
	"strings"
)

// Decode keys and values in source order. Only splice changed spans so
// approval diffs retain duplicate members, spelling and formatting.
type captureJSON struct {
	decoder *json.Decoder
	source  string
	out     strings.Builder
	copied  int
}

func redactJSONSpans(source string) string {
	c := captureJSON{decoder: json.NewDecoder(strings.NewReader(source)), source: source}
	c.decoder.UseNumber()
	if err := c.value(false); err != nil {
		return redacted
	}
	if c.copied == 0 {
		return source
	}
	c.out.WriteString(source[c.copied:])
	return c.out.String()
}

func (c *captureJSON) replace(start int, value string) error {
	end := int(c.decoder.InputOffset())
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	c.out.WriteString(c.source[c.copied:start])
	c.out.Write(encoded)
	c.copied = end
	return nil
}

func (c *captureJSON) value(maskStrings bool) error {
	offset := int(c.decoder.InputOffset())
	token, err := c.decoder.Token()
	if err != nil {
		return err
	}
	switch v := token.(type) {
	case json.Delim:
		for c.decoder.More() {
			if v == '{' {
				err = c.member(maskStrings)
			} else {
				err = c.value(maskStrings)
			}
			if err != nil {
				return err
			}
		}
		_, err = c.decoder.Token()
	case string:
		safe := redacted
		if !maskStrings {
			safe = redactCaptureFloor(v)
		}
		if safe != v {
			return c.replace(offset+strings.IndexByte(c.source[offset:], '"'), safe)
		}
	}
	return err
}

func (c *captureJSON) member(maskStrings bool) error {
	token, err := c.decoder.Token()
	if err != nil {
		return err
	}
	name := token.(string)
	if !maskStrings && captureCredential(name) {
		var raw json.RawMessage
		if err := c.decoder.Decode(&raw); err != nil {
			return err
		}
		return c.replace(int(c.decoder.InputOffset())-len(raw), redacted)
	}
	return c.value(maskStrings || secretValueMapNames[strings.ToLower(strings.TrimSpace(name))])
}
