// Package rowcolumns reads the columns that an agent wrote in a workflow record.
package rowcolumns

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// Reader reads the values of one row and keeps the first refusal in Err.
type Reader struct {
	Row map[string]any
	Err error
}

func (c *Reader) refuse(column, reason string) {
	if c.Err == nil {
		c.Err = &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"field": column, "reason": reason}}
	}
}

// Text never takes a number or a blob for text, since an approval would show
// another value than the one that is stored.
func (c *Reader) Text(column string) string {
	value := c.Row[column]
	if value == nil {
		return ""
	}
	text, ok := value.(string)
	if !ok || !utf8.ValidString(text) {
		c.refuse(column, "expected_text")
		return ""
	}
	return text
}

// JSON decodes a column. One left out or NULL leaves into as it is.
func (c *Reader) JSON(column string, into any) {
	text := c.Text(column)
	if text == "" && c.Row[column] == nil || c.Err != nil {
		return
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	if dec.Decode(into) != nil || !errors.Is(dec.Decode(new(any)), io.EOF) {
		c.refuse(column, "expected_json")
	}
}
