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

func (s *session) misplacedSecret() error {
	e := &SecretPlaceError{}
	for _, name := range slices.Sorted(maps.Keys(s.store.policy.WritableRecords)) {
		for _, column := range s.store.policy.WritableRecords[name].Write.Columns {
			if column.Authority == recordrelations.ColumnAgent && column.KeepsText() {
				e.Tables = append(e.Tables, name)
				break
			}
		}
	}
	return e
}

func (s *session) holdsSecret(text string) bool {
	return s.store.in.Secrets != nil && s.store.in.Secrets.Holds(text)
}

func (s *session) shown(text string) string {
	if s.store.in.Secrets == nil {
		return text
	}
	return s.store.in.Secrets.Shown(text)
}

// storedText gives a statement with secrets the text that its rows keep. It
// reports whether the statement has any, which then must write such a row.
func (s *session) storedText(text string, tokens []string) (string, []string, bool, error) {
	if !s.holdsSecret(text) {
		return text, tokens, false, nil
	}
	held := slices.ContainsFunc(tokens, s.holdsSecret)
	if !held {
		// It stands in a comment.
		return s.shown(text), tokens, false, nil
	}
	if !admit.PlacesInRows(tokens, s.holdsSecret) {
		return "", nil, true, s.misplacedSecret()
	}
	out := make([]string, len(tokens))
	for i, token := range tokens {
		stored, whole := s.store.in.Secrets.Stored(token)
		if !whole {
			return "", nil, true, s.misplacedSecret()
		}
		out[i] = stored
	}
	stored, whole := s.store.in.Secrets.Stored(text)
	if !whole {
		stored = s.shown(text)
	}
	return stored, out, true, nil
}
