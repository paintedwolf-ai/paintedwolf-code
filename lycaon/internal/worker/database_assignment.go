package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// assignmentRead tells a missing assignment row from a failure to read it. A
// canceled transaction may surface as a driver error, so the cancellation
// itself is what the caller sees.
func assignmentRead(ctx context.Context, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return workspace.ErrStale
	}
	if canceled := ctx.Err(); err != nil && canceled != nil {
		return canceled
	}
	return workspace.Unreadable(err)
}

// DatabaseAssignment binds a worker's databases to its job and the job's run.
// The run outlasts a wait, so a command that waits, and whatever it left
// running, keeps the databases it started with. A lost attempt ends it.
func (r *TaskReads) DatabaseAssignment(ctx context.Context, project, parent, child string) (job string, run int64, err error) {
	if r == nil || r.store == nil {
		return "", 0, workspace.ErrUnavailable
	}
	row, err := r.store.queries.GetLatestWorkerJobByChildSession(ctx, db.NullString(child))
	if err != nil {
		return "", 0, assignmentRead(ctx, err)
	}
	if !assignedTo(row, project, parent, child) {
		return "", 0, workspace.ErrStale
	}
	current, err := r.store.queries.GetWorkerRun(ctx, db.GetWorkerRunParams{Attempt: row.Attempt, WorkerJobID: row.ID})
	if err != nil {
		return "", 0, assignmentRead(ctx, err)
	}
	live, err := r.store.runLives(row, current.Waits == 1)
	if err != nil {
		return "", 0, workspace.Unreadable(err)
	}
	if !live {
		return "", 0, workspace.ErrStale
	}
	return row.ID, current.Run, nil
}

func assignedTo(row db.WorkerJobs, project, parent, child string) bool {
	return row.ID != "" && row.Attempt >= 1 && project != "" && parent != "" && child != "" && parent != child &&
		row.ProjectID == project && row.ParentSessionID.String == parent && row.ChildSessionID.String == child
}

// runLives reports whether the job's run can still act. waits holds if its
// latest attempt ended in a wait.
func (s *SQLStore) runLives(row db.WorkerJobs, waits bool) (bool, error) {
	if row.CancelRequestedAt.Valid {
		return false, nil
	}
	switch api.WorkerStatus(row.Status) {
	case api.WorkerStatusRunning:
		if row.ClaimToken.String == "" {
			return false, nil
		}
		until, err := db.TimePtrFromNull(row.LeaseExpiresAt)
		return err == nil && jobstate.LeaseHeld(until, s.now()), err
	case api.WorkerStatusWaiting, api.WorkerStatusPending, api.WorkerStatusHeld:
		// No claim is held until the wait is over and a runner takes the job again.
		return waits, nil
	case api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled:
		return false, nil
	default:
		return false, fmt.Errorf("worker job %s has unknown status %q", row.ID, row.Status)
	}
}
