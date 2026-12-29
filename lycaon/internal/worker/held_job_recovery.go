package worker

import (
	"context"
	"errors"
	"fmt"
)

// SettleLeftHeldJobs ends each pause hold that an earlier engine process left
// behind after its workflow run stopped holding workers, before any worker can
// start.
func (q *SQLQueue) SettleLeftHeldJobs(ctx context.Context) error {
	left, err := q.store.queries.ListLeftHeldWorkerJobs(ctx)
	if err != nil {
		return fmt.Errorf("list held jobs left behind: %w", err)
	}
	var errs []error
	for _, jobID := range left {
		if err := q.Cancel(ctx, jobID, nil); err != nil {
			errs = append(errs, fmt.Errorf("settle held job %s: %w", jobID, err))
		}
	}
	return errors.Join(errs...)
}
