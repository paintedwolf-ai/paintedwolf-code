package secretcap

import (
	"cmp"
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

// NoteSpelling records the text that states a value at a known place of the
// file, when no known spelling of the value stands there.
func (r *Resolution) NoteSpelling(id, text string) {
	if r == nil || text == "" || r.values[id].value == "" || r.recognizes(id, text) {
		return
	}
	if r.spellings == nil {
		r.spellings = map[string][]string{}
	}
	r.spellings[id] = append(r.spellings[id], text)
}

// spelled lists every text that stands for a value, the longest first.
func (r *Resolution) spelled(id string) []string {
	value := r.values[id].value
	if value == "" {
		return nil
	}
	out := append([]string{value}, secretmatch.EncodedForms(value)...)
	out = append(out, r.spellings[id]...)
	slices.SortStableFunc(out, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	return out
}

// RestoreReviewed turns the text a person approved, in which references stand
// for values, back into file content. shown are the texts the review was made
// from: a reference stands for the spelling it hid there.
func (r *Resolution) RestoreReviewed(approved string, shown ...string) (string, error) {
	if !r.Resolved() {
		return r.Substitute(approved)
	}
	for _, text := range shown {
		if r.ReferenceEchoes(text) == approved {
			return text, nil
		}
	}
	for id := range r.values {
		token := secretmatch.ReferenceToken(id)
		if !strings.Contains(approved, token) {
			continue
		}
		hidden := r.hiddenSpellings(id, shown)
		if len(hidden) > 1 {
			return "", errSeveralSpelling
		}
		if len(hidden) == 1 {
			approved = strings.ReplaceAll(approved, token, hidden[0])
		}
	}
	return r.Substitute(approved)
}

// hiddenSpellings are the texts of one value that its reference replaced.
func (r *Resolution) hiddenSpellings(id string, shown []string) []string {
	var hidden []string
	rest := slices.Clone(shown)
	for _, spelling := range r.spelled(id) {
		found := false
		for i, text := range rest {
			found = found || strings.Contains(text, spelling)
			rest[i] = strings.ReplaceAll(text, spelling, "\x00")
		}
		if found {
			hidden = append(hidden, spelling)
		}
	}
	return hidden
}
