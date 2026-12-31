package worker

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// CancelJob finalizes a job as canceled (CAS on non-terminal status). A
// non-empty checkpoint keeps the stopped round's changes pending.
func (s *SQLStore) CancelJob(ctx context.Context, id string, result *api.WorkerResult, kept keptChanges) (bool, error) {
	won, _, err := s.cancelJob(ctx, id, result, kept)
	return won, err
}

func (s *SQLStore) cancelJob(ctx context.Context, id string, result *api.WorkerResult, kept keptChanges) (bool, settlementOutcome, error) {
	if result == nil {
		result = &api.WorkerResult{Status: "canceled"}
	}
	resultJSON, err := db.MarshalJSON(result)
	if err != nil {
		return false, settlementOutcome{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, settlementOutcome{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	job, err := q.GetWorkerJob(ctx, id)
	if db.IsNoRows(err) {
		return false, settlementOutcome{}, nil
	}
	if err != nil {
		return false, settlementOutcome{}, err
	}

	completedAt := timelayout.Format(time.Now().UTC())
	n, err := q.CancelWorkerJob(ctx, db.CancelWorkerJobParams{
		ResultJson:     resultJSON,
		RecoveryNotice: db.NullString(kept.recoveryNotice()),
		CompletedAt:    sql.NullString{String: completedAt, Valid: true},
		KeptCheckpoint: kept.checkpointID,
		ID:             id,
	})
	if err != nil || n != 1 {
		return n == 1, settlementOutcome{}, err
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
			return false, settlementOutcome{}, attemptErr
		}
		if attemptRows != 1 {
			return false, settlementOutcome{}, fmt.Errorf("running worker %s missing active attempt", id)
		}
	}
	resultID := uuid.NewString()
	if err := insertCanceledWorkerResult(ctx, tx, resultID, id, claimToken, resultJSON, completedAt); err != nil {
		return false, settlementOutcome{}, err
	}
	if err := withholdUnadmittedOutcome(ctx, q, job, completedAt); err != nil {
		return false, settlementOutcome{}, err
	}
	if err := withholdUnadmittedOutcome(ctx, q, job, completedAt); err != nil {
		return false, settlementOutcome{}, err
	}
	alreadyOrphaned := api.WorkerMergeStatus(strings.TrimSpace(db.StringFromNull(job.MergeStatus))) == api.WorkerMergeStatusOrphaned
	if err := endJobTx(ctx, tx, q, questionledgers.WorkerFinish{
		JobID: id, ResultID: resultID, JobStatus: api.WorkerStatusCanceled, ResultStatus: result.Status,
		MergeStatus: settledMergeStatus(kept.checkpointID, alreadyOrphaned),
	}); err != nil {
		return false, settlementOutcome{}, err
	}
	var mergeStatus api.WorkerMergeStatus
	if kept.checkpointID != "" {
		mergeStatus = api.WorkerMergeStatusPending
	}
	next, err := s.settleWorkerRoundTx(ctx, tx, q, id, *result, mergeStatus, "", kept.checkpointID, completedAt)
	if err != nil {
		return false, settlementOutcome{}, err
	}
	if alreadyOrphaned {
		if _, err := q.SetWorkerJobMergeStatus(ctx, db.SetWorkerJobMergeStatusParams{
			MergeStatus: db.NullString(string(api.WorkerMergeStatusOrphaned)), ID: id,
		}); err != nil {
			return false, settlementOutcome{}, err
		}
		if err := disposeWorkerRound(ctx, q, id, api.WorkerMergeStatusOrphaned, ""); err != nil {
			return false, settlementOutcome{}, err
		}
	}
	if err := owedresults.WithdrawQuestionTx(ctx, tx, id); err != nil {
		return false, settlementOutcome{}, err
	}
	if err := owedresults.OpenWorkerTx(ctx, tx, owedresults.KindWorkerResult, id); err != nil {
		return false, settlementOutcome{}, err
	}
	if err := s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, id); err != nil {
		return false, settlementOutcome{}, err
	}
	if err := tx.Commit(); err != nil {
		return false, settlementOutcome{}, err
	}
	s.notify()
	return true, next, nil
}

// withholdUnadmittedOutcome marks a held job's outcome delivered when no round
// was admitted for it. The operation that queued the job reports why, so the
// coordinator has no outcome to hear.
func withholdUnadmittedOutcome(ctx context.Context, q *db.Queries, job db.WorkerJobs, completedAt string) error {
	if api.WorkerStatus(job.Status) != api.WorkerStatusHeld {
		return nil
	}
	if _, err := q.GetWorkerRoundByJob(ctx, job.ID); !db.IsNoRows(err) {
		return err
	}
	_, err := q.MarkWorkerCurrentOutcomeDelivered(ctx, db.MarkWorkerCurrentOutcomeDeliveredParams{
		WorkerJobID: job.ID,
		DeliveredAt: sql.NullString{String: completedAt, Valid: true},
	})
	return err
}

func insertCanceledWorkerResult(ctx context.Context, tx *sql.Tx, resultID, jobID, claimToken string, resultJSON sql.NullString, createdAt string) error {
	return db.New(tx).InsertCanceledWorkerResult(ctx, db.InsertCanceledWorkerResultParams{
		ID: resultID, WorkerJobID: jobID, ClaimToken: claimToken,
		ResultJson: resultJSON, CreatedAt: createdAt,
	})
}

// settledMergeStatus returns what remains to decide about the changes of a round
// that failed or was stopped: a kept checkpoint waits for the coordinator unless
// the round's changes were already set aside.
func settledMergeStatus(keptCheckpoint string, orphaned bool) api.WorkerMergeStatus {
	switch {
	case orphaned:
		return api.WorkerMergeStatusOrphaned
	case strings.TrimSpace(keptCheckpoint) != "":
		return api.WorkerMergeStatusPending
	}
	return ""
}
