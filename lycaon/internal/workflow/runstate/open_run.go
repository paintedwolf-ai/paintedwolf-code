package runstate

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// RequireOpenRun refuses to tie anything more to a run that has ended. It is
// asked with the queries of the transaction that writes, so an end of the run
// comes either before the write, which is then refused, or after it, and then
// finds what was written. A paused run has not ended.
func RequireOpenRun(ctx context.Context, q *db.Queries, runID string) error {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil
	}
	status, err := q.GetWorkflowRunStatus(ctx, runID)
	if db.IsNoRows(err) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return RefuseEnded(&api.WorkflowRun{ID: runID, Status: api.WorkflowRunStatus(status)})
}

// IsEnded reports that RequireOpenRun refused: the run has ended or is gone.
// A failed read says neither.
func IsEnded(err error) bool {
	_, ended := IsNotRunnable(err)
	return ended || errors.Is(err, ErrNotFound)
}

// RefuseEnded is RequireOpenRun for a run that is written at the revision it
// was read at.
func RefuseEnded(run *api.WorkflowRun) error {
	if run.Status.IsTerminal() {
		return &NotRunnableError{RunID: run.ID, Status: run.Status, Reason: string(run.Status)}
	}
	return nil
}
