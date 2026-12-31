package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// CountRunning returns the number of running jobs for an execution target.
func (s *SQLStore) CountRunning(ctx context.Context, target api.ExecutionTarget) (int, error) {
	n, err := s.queries.CountRunningWorkerJobs(ctx, string(target))
	return int(n), err
}

// ClaimNext admits the selected session before atomically taking its job.
// A pending job whose row cannot be decoded is left out until repaired so
// healthy jobs behind it still start, and is reported when no other job can;
// a database error ends the claim.
func (s *SQLStore) ClaimNext(ctx context.Context, req ClaimRequest, maxRunning int, admission TaskAdmission) (*api.WorkerTask, error) {
	target, err := api.ResolveExecutionTarget(req.ExecutionTarget)
	if err != nil {
		return nil, err
	}
	var afterCreatedAt, afterID string
	var refused error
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
		next, err := s.queries.NextPendingWorkerJob(ctx, db.NextPendingWorkerJobParams{
			EligibleMs:      s.now().UnixMilli(),
			ExecutionTarget: string(target),
			ProjectID:       req.ProjectID,
			AfterCreatedAt:  afterCreatedAt,
			AfterID:         afterID,
		})
		if db.IsNoRows(err) {
			if refused != nil {
				return nil, refused
			}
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
		if errors.Is(err, ErrWorkerPrerequisitesPending) {
			afterCreatedAt, afterID = next.CreatedAt, next.ID
			continue
		}
		if db.IsDamaged(err) || errors.Is(err, jobstate.ErrUnreadableAssignment) {
			s.damaged.LeaveOut(ctx, next.ID, "a pending worker job cannot be read and is left out until it is repaired",
				"job_id", next.ID, "error", err)
			refused = errors.Join(refused, fmt.Errorf("%w: %w", jobstate.ErrUnreadableAssignment, err))
			afterCreatedAt, afterID = next.CreatedAt, next.ID
			continue
		}
		if err == nil {
			s.damaged.Read(next.ID)
		}
		return task, err
	}
}

func (s *SQLStore) claimJob(ctx context.Context, id string, req ClaimRequest, maxRunning int) (*api.WorkerTask, error) {
	now := time.Now().UTC()
	claimToken := uuid.NewString()
	var task *api.WorkerTask
	claimErr := s.inTx(ctx, func(q *db.Queries, tx *sql.Tx) error {
		claimed, err := q.ClaimWorkerJob(ctx, db.ClaimWorkerJobParams{
			EligibleMs: s.now().UnixMilli(),
			ID:         id, MaxRunning: int64(maxRunning),
			StartedAt:      db.NullString(timelayout.Format(now)),
			ClaimedBy:      db.NullString(req.ClaimedBy),
			ClaimToken:     db.NullString(claimToken),
			HeartbeatAt:    db.NullString(timelayout.Format(now)),
			LeaseExpiresAt: db.NullString(timelayout.Format(now.Add(workerClaimLease))),
		})
		if err != nil {
			return err
		}
		row, err := q.GetWorkerJob(ctx, claimed)
		if err != nil {
			return err
		}
		task, err = s.jobs.ForClaim(ctx, tx, row)
		if err != nil {
			return err
		}
		if err := workerrecords.CheckInstructions(ctx, q, task.WorkerRecordID); err != nil {
			return err
		}
		if !api.PrerequisitesReady(task) {
			return ErrWorkerPrerequisitesPending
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
		return nil
	})
	if db.IsNoRows(claimErr) {
		return nil, ErrNoPendingJobs
	}
	if claimErr != nil {
		return nil, claimErr
	}
	return task, nil
}
