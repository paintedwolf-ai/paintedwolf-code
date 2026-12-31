package secretcap

import (
	"cmp"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

var errSeveralSpellings = errors.New("the file writes one secret in several ways, so an edited review cannot be put back")

// spelled lists every text that stands for a value, the longest first.
func (r *Resolution) spelled(id string) []string {
	value := r.values[id].value
	if value == "" {
		return nil
	}
	out := append([]string{value}, secretmatch.EncodedForms(value)...)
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
			return "", errSeveralSpellings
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
