package worker

import (
	"context"
	"database/sql"
	"errors"
	"github.com/lycaon/lycaon/internal/timelayout"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// CountRunning returns the number of running jobs for an execution target.
func (s *SQLStore) CountRunning(ctx context.Context, target api.ExecutionTarget) (int, error) {
	n, err := s.queries.CountRunningWorkerJobs(ctx, string(target))
	return int(n), err
}

// ClaimNext admits the selected session before atomically taking its job.
func (s *SQLStore) ClaimNext(ctx context.Context, req ClaimRequest, maxRunning int, admission TaskAdmission) (*api.WorkerTask, error) {
	target, err := api.ResolveExecutionTarget(req.ExecutionTarget)
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if maxRunning > 0 {
			n, err := s.CountRunning(ctx, target)
			if err != nil {
				return nil, err
			}
			if n >= maxRunning {
				return nil, ErrMaxWorkers
			}
		}
		next, err := s.queries.NextPendingWorkerJob(ctx, db.NextPendingWorkerJobParams{EligibleMs: s.now().UnixMilli(), ExecutionTarget: string(target), ProjectID: req.ProjectID})
		if db.IsNoRows(err) {
			return nil, ErrNoPendingJobs
		}
		if err != nil {
			return nil, err
		}
		var task *api.WorkerTask
		claim := func() error {
			var err error
			task, err = s.claimJob(ctx, next.ID, req, maxRunning)
			return err
		}
		if admission == nil {
			err = claim()
		} else {
			err = admission.WithTaskAdmission(ctx, api.WorkerTask{ParentSessionID: db.StringFromNull(next.ParentSessionID)}, claim)
		}
		if errors.Is(err, ErrNoPendingJobs) {
			continue
		}
		return task, err
	}
}

func (s *SQLStore) claimJob(ctx context.Context, id string, req ClaimRequest, maxRunning int) (*api.WorkerTask, error) {
	now := time.Now().UTC()
	claimToken := uuid.NewString()
	// Held before it is recorded, so that recovery never finds it without its holder.
	s.claims.hold(claimToken)
	var task *api.WorkerTask
	claimErr := s.inTx(ctx, func(q *db.Queries, tx *sql.Tx) error {
		claimed, err := q.ClaimWorkerJob(ctx, db.ClaimWorkerJobParams{
			EligibleMs: s.now().UnixMilli(),
			ID:         id, MaxRunning: int64(maxRunning),
			StartedAt:  db.NullString(timelayout.Format(now)),
			ClaimedBy:  db.NullString(req.ClaimedBy),
			ClaimToken: db.NullString(claimToken),
		})
		if err != nil {
			return err
		}
		if err := q.InsertWorkerAttempt(ctx, db.InsertWorkerAttemptParams{
			ID:          uuid.NewString(),
			ClaimToken:  claimToken,
			StartedAt:   timelayout.Format(now),
			WorkerJobID: claimed,
		}); err != nil {
			return err
		}
		if err := s.emitJobTx(ctx, tx, claimed); err != nil {
			return err
		}
		row, err := q.GetWorkerJob(ctx, claimed)
		if err != nil {
			return err
		}
		task, err = s.jobs.FromRow(ctx, tx, row)
		return err
	})
	if claimErr != nil {
		s.claims.letGo(claimToken)
	}
	if db.IsNoRows(claimErr) {
		return nil, ErrNoPendingJobs
	}
	if claimErr != nil {
		return nil, claimErr
	}
	return task, nil
}
