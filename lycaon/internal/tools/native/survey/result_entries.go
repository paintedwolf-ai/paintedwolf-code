package survey

import (
	"encoding/json"
	"strings"
)

// GrepResultEntries is the number of matches a grep result body lists.
func GrepResultEntries(body string) (int, bool) {
	var page struct {
		Matches []json.RawMessage `json:"matches"`
	}
	if !decodeResultBody(body, &page) {
		return 0, false
	}
	return len(page.Matches), true
}

// FindResultEntries is the number of entries a find result body lists.
func FindResultEntries(body string) (int, bool) {
	var page struct {
		Results []json.RawMessage `json:"results"`
	}
	if !decodeResultBody(body, &page) {
		return 0, false
	}
	return len(page.Results), true
}

// decodeResultBody reads the result object a tool wrote; text the host
// appended after it is not part of the result.
func decodeResultBody(body string, into any) bool {
	return json.NewDecoder(strings.NewReader(body)).Decode(into) == nil
}
