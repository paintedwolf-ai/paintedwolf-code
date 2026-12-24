package shell

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/graphsql"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
)

// Graph sentinels keep their kind through statement and driver wrapping.
func TestGraphErrorKinds(t *testing.T) {
	for err, want := range map[error]ErrorKind{graph.ErrLimit: BudgetExceeded, graphsql.ErrGeneration: Stale, graph.ErrRevoked: SourceChanged} {
		wrapped := &StatementError{Index: 1, Err: fmt.Errorf("vtab: %w", err)}
		if Kind(err) != want || Kind(wrapped) != want {
			t.Fatalf("%v: %s / %s", err, Kind(err), Kind(wrapped))
		}
	}
}
