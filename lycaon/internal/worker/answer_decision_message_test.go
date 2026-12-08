package worker

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// A decision answer is read back only from a row its kind declares; the same
// text in any other row is not an answer.
func TestDecisionAnswerIsReadOnlyFromItsDeclaredRow(t *testing.T) {
	for _, by := range []string{"coordinator", "user"} {
		written := DecisionAnswerMessage("first option", by)
		for _, kind := range append(api.AllMessageKindValues(), "") {
			row := written
			row.Kind = kind
			option, resolvedBy, ok := DecisionAnswerFromMessage(row)
			want := kind == api.MessageKindWorkerDecisionAnswer
			if ok != want {
				t.Errorf("resolved by %s, kind %q: read as answer %v, want %v", by, kind, ok, want)
			}
			if want && (option != "first option" || resolvedBy != by) {
				t.Errorf("resolved by %s: read %q by %q", by, option, resolvedBy)
			}
		}
	}
}
