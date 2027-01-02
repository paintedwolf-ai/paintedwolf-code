package shell

import (
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// SecretText knows the stand-ins that a script's text has for secrets.
type SecretText interface {
	// Holds reports that a stand-in is in text.
	Holds(text string) bool
	// Shown is text as a person or the model reads it.
	Shown(text string) string
	// Stored is text as a row keeps it, with the reference of each secret. It
	// reports false for a secret that has no lasting reference.
	Stored(text string) (string, bool)
}

// SecretPlaceError refuses a secret that stands outside the text of a row.
type SecretPlaceError struct {
	// Tables are the relations in whose rows this call may write text.
	Tables []string
}

func (*SecretPlaceError) Error() string { return "secret outside the text of a row" }

// RejectCode implements recordrelations.CodedError.
func (*SecretPlaceError) RejectCode() policycode.Code { return policycode.SecretValueOpaque }

// RejectData implements recordrelations.CodedError.
func (e *SecretPlaceError) RejectData() map[string]any {
	return map[string]any{"secret_in_sql": true, "secret_row_tables": e.Tables}
}

// statementSecrets judges where the secrets of a statement stand. A nil text
// means that the call has none.
type statementSecrets struct {
	text     SecretText
	writable map[string]recordrelations.Relation
}

func (s *session) secrets() statementSecrets {
	return statementSecrets{text: s.store.in.Secrets, writable: s.store.policy.WritableRecords}
}

func (t statementSecrets) misplaced() error {
	e := &SecretPlaceError{}
	for _, name := range slices.Sorted(maps.Keys(t.writable)) {
		for _, column := range t.writable[name].Write.Columns {
			if column.Authority == recordrelations.ColumnAgent && column.KeepsText() {
				e.Tables = append(e.Tables, name)
				break
			}
		}
	}
	return e
}

func (t statementSecrets) holds(text string) bool {
	return t.text != nil && t.text.Holds(text)
}

func (t statementSecrets) shown(text string) string {
	if t.text == nil {
		return text
	}
	return t.text.Shown(text)
}

// storedText gives a statement with secrets the text that its rows keep. It
// reports whether the statement has any, which then must write such a row.
func (t statementSecrets) storedText(text string, tokens []string) (string, []string, bool, error) {
	if !t.holds(text) {
		return text, tokens, false, nil
	}
	held := slices.ContainsFunc(tokens, t.holds)
	if !held {
		// It stands in a comment.
		return t.shown(text), tokens, false, nil
	}
	if !admit.PlacesInRows(tokens, t.holds) {
		return "", nil, true, t.misplaced()
	}
	out := make([]string, len(tokens))
	for i, token := range tokens {
		stored, whole := t.text.Stored(token)
		if !whole {
			return "", nil, true, t.misplaced()
		}
		out[i] = stored
	}
	stored, whole := t.text.Stored(text)
	if !whole {
		stored = t.shown(text)
	}
	return stored, out, true, nil
}
