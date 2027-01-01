package secretcap

import (
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

var (
	errUnquotable      = errors.New("the secret value is not valid text")
	errSeveralSpelling = errors.New("the file writes one secret in several ways, so an edited review cannot be put back")
)

// QuoteForFile is how a structured file states a text that holds a value of
// this invocation, so that every later screen finds the value there. Any other
// text returns "".
func (r *Resolution) QuoteForFile(text string) (string, error) {
	if r == nil {
		return "", nil
	}
	for _, v := range r.values {
		if v.value == "" || !strings.Contains(text, v.value) {
			continue
		}
		quoted, ok := secretmatch.QuotedLine(text)
		if !ok {
			return "", errUnquotable
		}
		return quoted, nil
	}
	return "", nil
}

// recognizes reports whether text holds a known spelling of a value.
func (r *Resolution) recognizes(id, text string) bool {
	return slices.ContainsFunc(r.spelled(id), func(spelling string) bool { return strings.Contains(text, spelling) })
}

// NoteEncoding records a text made from a value and what surrounds it, which no
// known spelling of the value alone covers.
func (r *Resolution) NoteEncoding(id, text string) {
	if r == nil || text == "" || r.values[id].value == "" || slices.Contains(r.spellings[id], text) {
		return
	}
	if r.spellings == nil {
		r.spellings = map[string][]string{}
	}
	r.spellings[id] = append(r.spellings[id], text)
}

// NoteSpelling records the text that states a value at a known place of the
// file, when no known spelling of the value stands there.
func (r *Resolution) NoteSpelling(id, text string) {
	if r != nil && !r.recognizes(id, text) {
		r.NoteEncoding(id, text)
	}
}

// spelled lists every text that stands for a value.
func (r *Resolution) spelled(id string) []string {
	value := r.values[id].value
	if value == "" {
		return nil
	}
	out := append([]string{value}, secretmatch.EncodedForms(value)...)
	return append(out, r.spellings[id]...)
}
