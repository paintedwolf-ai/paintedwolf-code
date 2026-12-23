package worker

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// CancelOwnership identifies the host-owned operation that won a job's
// cancellation transition. When attached via WithCancelOwnership and the caller
// wins CancelJob, the ownership record is inserted into worker_operations inside
// the same SQLite transaction as the job's canceled status update.
type CancelOwnership struct {
	OperationID string
	SessionID   string
	Kind        string
	BatchID     string
}

type cancelOwnershipContextKey struct{}

// WithCancelOwnership attaches structured cancellation ownership metadata to ctx.
func WithCancelOwnership(ctx context.Context, owner CancelOwnership) context.Context {
	return context.WithValue(ctx, cancelOwnershipContextKey{}, owner)
}

func cancelOwnershipFromContext(ctx context.Context) (CancelOwnership, bool) {
	if ctx == nil {
		return CancelOwnership{}, false
	}
	owner, ok := ctx.Value(cancelOwnershipContextKey{}).(CancelOwnership)
	if !ok {
		return CancelOwnership{}, false
	}
	owner.OperationID = strings.TrimSpace(owner.OperationID)
	owner.SessionID = strings.TrimSpace(owner.SessionID)
	owner.Kind = strings.TrimSpace(owner.Kind)
	owner.BatchID = strings.TrimSpace(owner.BatchID)
	if owner.OperationID == "" || owner.SessionID == "" || owner.Kind == "" {
		return CancelOwnership{}, false
	}
	return owner, true
}

// CancelJob finalizes a job as canceled (CAS on non-terminal status). A
// non-empty keptCheckpoint keeps the stopped round's changes pending.
func (s *SQLStore) CancelJob(ctx context.Context, id string, result *api.WorkerResult, keptCheckpoint string) (bool, error) {
	if result == nil {
		result = &api.WorkerResult{Status: "canceled"}
	}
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
	n, err := q.CancelWorkerJob(ctx, db.CancelWorkerJobParams{
		ResultJson:     resultJSON,
		CompletedAt:    sql.NullString{String: completedAt, Valid: true},
		KeptCheckpoint: keptCheckpoint,
		ID:             id,
	})
	if err != nil || n != 1 {
		return n == 1, err
	}
	if owner, hasOwner := cancelOwnershipFromContext(ctx); hasOwner {
		receiptBytes, marshalErr := json.Marshal(struct {
			BatchID string `json:"batch_id,omitempty"`
			JobID   string `json:"job_id"`
		}{
			BatchID: owner.BatchID,
			JobID:   id,
		})
		if marshalErr != nil {
			return false, marshalErr
		}
		sum := sha256.Sum256(receiptBytes)
		if opErr := q.InsertWorkerOperation(ctx, db.InsertWorkerOperationParams{
			OperationID:   owner.OperationID,
			SessionID:     owner.SessionID,
			Kind:          owner.Kind,
			RequestDigest: hex.EncodeToString(sum[:]),
			ReceiptJson:   string(receiptBytes),
			CreatedAt:     completedAt,
		}); opErr != nil {
			return false, opErr
		}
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
	resultID := uuid.NewString()
	if err := insertCanceledWorkerResult(ctx, tx, resultID, id, claimToken, resultJSON, completedAt); err != nil {
		return false, err
	}
	if _, err := q.SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(completedAt), CheckpointID: keptCheckpoint, JobID: id}); err != nil {
		return false, err
	}
	// A stopped worker's unanswered question goes with its round: transition
	// its exact decision_id to cleared inside the cancellation transaction.
	if decRow, decErr := q.GetWorkerDecisionByJob(ctx, id); decErr == nil {
		var active api.WorkerDecisionRequest
		if err := json.Unmarshal([]byte(decRow.DecisionJson), &active); err != nil {
			return false, fmt.Errorf("decode active decision for canceled job %s: %w", id, err)
		}
		if strings.TrimSpace(active.DecisionID) != "" {
			if err := questionledgers.RecordDecisionTransitionTx(ctx, tx, active.DecisionID, questionledgers.DecisionCleared, "", time.Now().UTC()); err != nil {
				return false, err
			}
		}
	} else if !db.IsNoRows(decErr) {
		return false, decErr
	}
	if err := q.DeleteWorkerDecisionByJob(ctx, id); err != nil {
		return false, err
	}
	cancelMergeStatus := api.WorkerMergeStatus("")
	if strings.TrimSpace(keptCheckpoint) != "" {
		cancelMergeStatus = api.WorkerMergeStatusPending
	}
	if err := appendWorkerCompletionEventsTx(ctx, q, tx, id, resultID, api.WorkerStatusCanceled, result.Status, false, cancelMergeStatus); err != nil {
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
