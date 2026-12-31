package shell

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/internal/graphsql"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Graph sentinels keep their kind through statement and driver wrapping.
func TestGraphErrorKinds(t *testing.T) {
	stopped := errors.Join(&relation.Filling{Read: 2, Total: 3}, context.Canceled)
	limit := &hardening.Limit{Time: 15 * time.Second}
	for err, want := range map[error]ErrorKind{
		graph.ErrLimit:                       BudgetExceeded,
		graphsql.ErrGeneration:               Stale,
		graph.ErrRevoked:                     SourceChanged,
		stopped:                              Interrupted,
		errors.Join(limit, stopped):          Filling,
		errors.Join(limit, context.Canceled): BudgetExceeded,
	} {
		wrapped := &StatementError{Index: 1, Err: fmt.Errorf("vtab: %w", err)}
		if Kind(err) != want || Kind(wrapped) != want {
			t.Fatalf("%v: %s / %s", err, Kind(err), Kind(wrapped))
		}
	}
}
