package secretcap

import (
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

var errSeveralSpellings = errors.New("the file writes one secret in several ways, so an edited review cannot be put back")

// spelled lists every text that stands for a value.
func (r *Resolution) spelled(id string) []string {
	value := r.values[id].value
	if value == "" {
		return nil
	}
	return append([]string{value}, secretmatch.EncodedForms(value)...)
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
	spellings := r.hiddenSpellings(shown)
	for id := range r.values {
		token := secretmatch.ReferenceToken(id)
		if !strings.Contains(approved, token) {
			continue
		}
		hidden := spellings[id]
		if len(hidden) > 1 {
			return "", errSeveralSpellings
		}
		if len(hidden) == 1 {
			approved = strings.ReplaceAll(approved, token, hidden[0])
		}
	}
	return r.Substitute(approved)
}

// hiddenSpellings are, by value, the texts that references replaced in shown.
func (r *Resolution) hiddenSpellings(shown []string) map[string][]string {
	hidden := map[string][]string{}
	for _, text := range shown {
		_, replaced := r.replaceSpellings(text)
		for _, s := range replaced {
			if !slices.Contains(hidden[s.id], s.text) {
				hidden[s.id] = append(hidden[s.id], s.text)
			}
		}
	}
	return hidden
}
