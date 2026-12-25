package worker

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/workerstate"
)

// SettleLeftHeldJobs ends each hold that an earlier engine process left behind,
// before any worker can start. A job whose round is recorded starts. A job
// without one belongs to a start that broke off, and a job held for a pause that
// is over belongs to a run that ended long ago; both are canceled.
func (q *SQLQueue) SettleLeftHeldJobs(ctx context.Context) error {
	left, err := q.store.queries.ListLeftHeldWorkerJobs(ctx)
	if err != nil {
		return fmt.Errorf("list held jobs left behind: %w", err)
	}
	var errs []error
	for _, job := range left {
		if job.HoldReason == string(workerstate.HeldForRound) && job.HasRound != 0 {
			err = q.ReleaseAdmitted(ctx, job.ID)
		} else {
			err = q.Cancel(ctx, job.ID, nil)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("settle held job %s: %w", job.ID, err))
		}
	}
	return errors.Join(errs...)
}
