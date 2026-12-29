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

// DatabaseAssignment binds a worker database to its current live attempt.
func (r *TaskReads) DatabaseAssignment(ctx context.Context, project, parent, child string) (string, int64, error) {
	if r == nil || r.store == nil {
		return "", 0, workspace.ErrUnavailable
	}
	row, err := r.store.queries.GetLatestWorkerJobByChildSession(ctx, db.NullString(child))
	if err != nil {
		return "", 0, assignmentRead(ctx, err)
	}
	valid, err := r.store.validDatabaseJob(row, project, parent, child)
	if err != nil {
		return "", 0, workspace.Unreadable(err)
	}
	if !valid {
		return "", 0, workspace.ErrStale
	}
	return row.ID, row.Attempt, nil
}

func (s *SQLStore) validDatabaseJob(row db.WorkerJobs, project, parent, child string) (bool, error) {
	if row.ID == "" || row.Attempt < 1 || row.CancelRequestedAt.Valid || row.ProjectID != project || row.ParentSessionID.String != parent || row.ChildSessionID.String != child || parent == child || child == "" || parent == "" || project == "" {
		return false, nil
	}
	switch api.WorkerStatus(row.Status) {
	case api.WorkerStatusRunning:
		if row.ClaimToken.String == "" {
			return false, nil
		}
		until, err := db.TimePtrFromNull(row.LeaseExpiresAt)
		return err == nil && jobstate.LeaseHeld(until, s.now()), err
	case api.WorkerStatusComplete, api.WorkerStatusPending, api.WorkerStatusWaiting, api.WorkerStatusFailed, api.WorkerStatusCanceled, api.WorkerStatusHeld:
		return false, nil
	default:
		return false, fmt.Errorf("worker job %s has unknown status %q", row.ID, row.Status)
	}
}
