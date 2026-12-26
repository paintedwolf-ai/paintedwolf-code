package worker

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/lycaon/lycaon/internal/timelayout"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// CancelJob finalizes a job as canceled (CAS on non-terminal status) and
// records what became of the stopped round's changes.
func (s *SQLStore) CancelJob(ctx context.Context, id string, result *api.WorkerResult, kept keptChanges) (bool, error) {
	if result == nil {
		result = &api.WorkerResult{Status: "canceled"}
	}
	kept.record(result)
	resultJSON, err := db.MarshalJSON(result)
	if err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	job, err := q.GetWorkerJob(ctx, id)
	if db.IsNoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	completedAt := timelayout.Format(time.Now().UTC())
	keepWorkspace, err := s.keepsWorkspace(ctx, tx, job, kept)
	if err != nil {
		return false, err
	}
	n, err := q.CancelWorkerJob(ctx, db.CancelWorkerJobParams{
		ResultJson:     resultJSON,
		CompletedAt:    sql.NullString{String: completedAt, Valid: true},
		KeptCheckpoint: kept.checkpointID,
		KeepWorkspace:  keepWorkspace,
		ID:             id,
	})
	if err != nil || n != 1 {
		return n == 1, err
	}
	claimToken := db.StringFromNull(job.ClaimToken)
	if claimToken != "" {
		attemptRows, attemptErr := q.CompleteWorkerAttempt(ctx, db.CompleteWorkerAttemptParams{
			Status:      "canceled",
			Error:       "canceled",
			FailureJson: sql.NullString{},
			CompletedAt: sql.NullString{String: completedAt, Valid: true},
			WorkerJobID: id,
			ClaimToken:  claimToken,
		})
		if attemptErr != nil {
			return false, attemptErr
		}
		if attemptRows != 1 {
			return false, fmt.Errorf("running worker %s missing active attempt", id)
		}
	}
	if err := insertCanceledWorkerResult(ctx, tx, id, claimToken, resultJSON, completedAt); err != nil {
		return false, err
	}
	if _, err := q.SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(completedAt), CheckpointID: kept.checkpointID, JobID: id}); err != nil {
		return false, err
	}
	if err := releaseCarriedChanges(ctx, q, id, kept.checkpointID); err != nil {
		return false, err
	}
	// A stopped worker's unanswered question goes with its round.
	if err := q.DeleteWorkerDecisionByJob(ctx, id); err != nil {
		return false, err
	}
	if _, err := q.CancelWorkerWaitLeases(ctx, db.CancelWorkerWaitLeasesParams{
		UpdatedAt: completedAt, ResolvedAt: sql.NullString{String: completedAt, Valid: true},
		WorkerJobID: sql.NullString{String: id, Valid: true},
	}); err != nil {
		return false, err
	}
	if err := s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, id); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	s.notify()
	return true, nil
}

// keepsWorkspace is 1 when an ended job's row goes on naming its workspace without a checkpoint. Either
// the workspace alone has the changes, or a damaged job does not make sure which workspace it names, so
// that was not looked at.
func (s *SQLStore) keepsWorkspace(ctx context.Context, tx *sql.Tx, job db.WorkerJobs, kept keptChanges) (int64, error) {
	if kept.any() && kept.checkpointID == "" {
		return 1, nil
	}
	task, err := jobstate.Readable(s.jobs.FromRow(ctx, tx, job))
	if err != nil {
		return 0, err
	}
	if db.StringFromNull(job.WorkspaceRelpath) != "" && task.WorkspaceRoot == "" {
		return 1, nil
	}
	return 0, nil
}

func insertCanceledWorkerResult(ctx context.Context, tx *sql.Tx, jobID, claimToken string, resultJSON sql.NullString, createdAt string) error {
	return db.New(tx).InsertCanceledWorkerResult(ctx, db.InsertCanceledWorkerResultParams{
		ID: uuid.NewString(), WorkerJobID: jobID, ClaimToken: claimToken,
		ResultJson: resultJSON, CreatedAt: createdAt,
	})
}

// ReleaseAdmittedJob makes a held job whose round is recorded claimable.
func (s *SQLStore) ReleaseAdmittedJob(ctx context.Context, id string) (bool, error) {
	return s.casInTx(ctx, id, func(q *db.Queries) (int64, error) {
		return q.ReleaseAdmittedWorkerJob(ctx, id)
	})
}

// HoldJob moves a pending job to held (CAS on pending).
func (s *SQLStore) HoldJob(ctx context.Context, id string) (bool, error) {
	return s.casInTx(ctx, id, func(q *db.Queries) (int64, error) {
		return q.HoldWorkerJob(ctx, id)
	})
}
