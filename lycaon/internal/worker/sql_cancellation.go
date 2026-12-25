package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// CancelJob finalizes a job as canceled (CAS on non-terminal status). A
// non-empty keptCheckpoint keeps the stopped round's changes pending,
// and the receipt of a batch abort commits with the cancellation it made.
func (s *SQLStore) CancelJob(ctx context.Context, id string, result *api.WorkerResult, keptCheckpoint string, abort *workerrecords.JobAbort) (bool, error) {
	won, _, err := s.cancelJob(ctx, id, result, keptCheckpoint, abort)
	return won, err
}

func (s *SQLStore) cancelJob(ctx context.Context, id string, result *api.WorkerResult, keptCheckpoint string, abort *workerrecords.JobAbort) (bool, settlementOutcome, error) {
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
		CompletedAt:    sql.NullString{String: completedAt, Valid: true},
		KeptCheckpoint: keptCheckpoint,
		ID:             id,
	})
	if err != nil || n != 1 {
		return n == 1, settlementOutcome{}, err
	}
	if abort != nil {
		if err := abort.Record(ctx, q, id, completedAt); err != nil {
			return false, settlementOutcome{}, err
		}
	}
	// The delivery of a round that stopped to ask covers its question, not this outcome.
	if err := q.ClearWorkerOutcomeDelivery(ctx, id); err != nil {
		return false, settlementOutcome{}, err
	}
	if err := withholdUnadmittedOutcome(ctx, q, job, completedAt); err != nil {
		return false, settlementOutcome{}, err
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
	alreadyOrphaned := api.WorkerMergeStatus(strings.TrimSpace(db.StringFromNull(job.MergeStatus))) == api.WorkerMergeStatusOrphaned
	// A stopped worker's unanswered question goes with its round: transition
	// its exact decision_id to cleared inside the cancellation transaction.
	if decRow, decErr := q.GetWorkerDecisionByJob(ctx, id); decErr == nil {
		var active api.WorkerDecisionRequest
		if err := json.Unmarshal([]byte(decRow.DecisionJson), &active); err != nil {
			return false, settlementOutcome{}, fmt.Errorf("decode active decision for canceled job %s: %w", id, err)
		}
		if strings.TrimSpace(active.DecisionID) != "" {
			if err := questionledgers.RecordDecisionTransitionTx(ctx, tx, active.DecisionID, questionledgers.DecisionCleared, "", time.Now().UTC()); err != nil {
				return false, settlementOutcome{}, err
			}
		}
	} else if !db.IsNoRows(decErr) {
		return false, settlementOutcome{}, decErr
	}
	if err := appendWorkerCompletionEventsTx(ctx, q, tx, id, resultID, api.WorkerStatusCanceled, result.Status, false, settledMergeStatus(keptCheckpoint, alreadyOrphaned)); err != nil {
		return false, settlementOutcome{}, err
	}
	var mergeStatus api.WorkerMergeStatus
	if keptCheckpoint != "" {
		mergeStatus = api.WorkerMergeStatusPending
	}
	next, err := s.settleWorkerRoundTx(ctx, tx, q, id, *result, mergeStatus, "", keptCheckpoint, completedAt)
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
	if err := q.DeleteWorkerDecisionByJob(ctx, id); err != nil {
		return false, settlementOutcome{}, err
	}
	if _, err := q.CancelWorkerWaitLeases(ctx, db.CancelWorkerWaitLeasesParams{
		UpdatedAt: completedAt, ResolvedAt: sql.NullString{String: completedAt, Valid: true},
		WorkerJobID: sql.NullString{String: id, Valid: true},
	}); err != nil {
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
	return q.MarkWorkerOutcomeDelivered(ctx, db.MarkWorkerOutcomeDeliveredParams{WorkerJobID: job.ID, DeliveredAt: completedAt})
}

func insertCanceledWorkerResult(ctx context.Context, tx *sql.Tx, resultID, jobID, claimToken string, resultJSON sql.NullString, createdAt string) error {
	return db.New(tx).InsertCanceledWorkerResult(ctx, db.InsertCanceledWorkerResultParams{
		ID: resultID, WorkerJobID: jobID, ClaimToken: claimToken,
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
