package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/lycaon/lycaon/internal/timelayout"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workspace"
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
	passedOver := []string{} // jobs whose folder is held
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
		passed, err := json.Marshal(passedOver)
		if err != nil {
			return nil, err
		}
		next, err := s.queries.NextPendingWorkerJob(ctx, db.NextPendingWorkerJobParams{EligibleMs: s.now().UnixMilli(), ExecutionTarget: string(target), ProjectID: req.ProjectID, PassedOverJson: string(passed)})
		if db.IsNoRows(err) {
			return nil, ErrNoPendingJobs
		}
		if err != nil {
			return nil, err
		}
		if held, err := s.folderHeld(ctx, next.ID); err != nil {
			return nil, err
		} else if held {
			passedOver = append(passedOver, next.ID)
			continue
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

// folderHeld reports whether the folder that a job would run in is held: the one it
// has run in before, or for a new round the one its worker keeps between rounds.
func (s *SQLStore) folderHeld(ctx context.Context, id string) (bool, error) {
	if !workspace.AnyBranchHeld() {
		return false, nil
	}
	task, ok, err := s.readTask(ctx, id)
	if err != nil {
		return false, err
	}
	if !ok {
		return true, nil
	}
	root := task.WorkspaceRoot
	if root == "" {
		round, err := s.queries.GetWorkerRoundByJob(ctx, id)
		if db.IsNoRows(err) || err == nil && !task.EffectiveScope().IsWrite() && round.ReviewSubjectJson == "" {
			return false, nil // it gets a folder of its own, or needs none
		}
		if err != nil {
			return false, err
		}
		lane, err := s.queries.GetLatestWorkerWorkspacePreparation(ctx, round.WorkerID)
		if db.IsNoRows(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		root = lane.PreparationRef
	}
	_, held := workspace.BranchHeld(root)
	return held, nil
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
	if db.IsNoRows(claimErr) {
		return nil, ErrNoPendingJobs
	}
	if claimErr != nil {
		return nil, claimErr
	}
	return task, nil
}
