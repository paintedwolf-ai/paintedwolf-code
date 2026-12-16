package hostsyntax

import "encoding/json"

// JSON is one JSON value.
type JSON struct{ text string }

func (j JSON) String() string { return j.text }

// NewJSON encodes v.
func NewJSON(v any) (JSON, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return JSON{}, err
	}
	return JSON{string(raw)}, nil
}
