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
	errHiddenPart      = errors.New("the edited text holds " + executionRedaction + ", which in this review can stand for a hidden part of a secret, so the edit cannot be put back")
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
	if strings.Contains(approved, executionRedaction) && slices.ContainsFunc(shown, r.masksPart) {
		return "", errHiddenPart
	}
	spellings := r.hiddenSpellings(shown)
	for id := range r.values {
		token := secretmatch.ReferenceToken(id)
		if !strings.Contains(approved, token) {
			continue
		}
		hidden := spellings[id]
		if len(hidden) > 1 {
			return "", errSeveralSpelling
		}
		if len(hidden) == 1 {
			approved = strings.ReplaceAll(approved, token, hidden[0])
		}
	}
	return r.Substitute(approved)
}

// masksPart reports a text in whose review the mask stands for a part of a
// value. In any other review it is ordinary text.
func (r *Resolution) masksPart(text string) bool {
	return strings.Count(r.ReferenceEchoes(text), executionRedaction) > strings.Count(text, executionRedaction)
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
