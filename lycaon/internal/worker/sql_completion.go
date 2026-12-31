package worker

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// JobCompletion records the durable outcome of settling one worker claim.
type JobCompletion struct {
	Committed   bool
	Suspended   bool
	NextJobID   string
	NextRound   int64
	NextRefused api.WorkerRoundNextRefused
}

type resultDelivery bool

const (
	deliveryPending  resultDelivery = false
	deliveryIncluded resultDelivery = true
)

// CompleteJob commits a job's result. A job that runs a worker round settles
// that round in the same transaction, linking the checkpoint its changes
// published; a job suspended on a decision leaves its round open.
func (s *SQLStore) CompleteJob(ctx context.Context, delivery resultDelivery, id string, result api.WorkerResult, claimToken string, mergeStatus api.WorkerMergeStatus, overlayPath, checkpointID, criteriaOutcomesJSON string) (JobCompletion, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return JobCompletion{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	completedAt := timelayout.Format(time.Now().UTC())
	_, decisionErr := q.GetWorkerDecisionByJob(ctx, id)
	if decisionErr != nil && !db.IsNoRows(decisionErr) {
		return JobCompletion{}, decisionErr
	}
	suspended := decisionErr == nil
	if suspended {
		result.Status = string(api.WorkerSummaryStatusNeedsDecision)
		result.Provenance = api.WorkerResultProvenanceDecisionPending
		mergeStatus = ""
		overlayPath = ""
	} else if result.Status == string(api.WorkerSummaryStatusNeedsDecision) {
		return JobCompletion{}, fmt.Errorf("worker %s requested suspension without a pending decision", id)
	}
	resultJSON, err := db.MarshalJSON(result)
	if err != nil {
		return JobCompletion{}, err
	}
	// Attach the overlay before completion retires the claim.
	if overlayPath != "" {
		overlayID, err := workspacebaseline.ID(overlayPath)
		if err != nil {
			return JobCompletion{}, err
		}
		n, err := q.SetWorkerJobOverlay(ctx, db.SetWorkerJobOverlayParams{
			WorkspaceOverlayID: db.NullString(overlayID), ID: id, ClaimToken: db.NullString(claimToken),
		})
		if err != nil {
			return JobCompletion{}, err
		}
		if n != 1 {
			return JobCompletion{}, nil
		}
	}
	var n int64
	if suspended {
		n, err = q.SuspendWorkerJobForDecision(ctx, db.SuspendWorkerJobForDecisionParams{
			ResultJson: resultJSON, CompletedAt: db.NullString(completedAt),
			ID: id, ClaimToken: db.NullString(claimToken),
		})
	} else {
		n, err = q.CompleteWorkerJob(ctx, db.CompleteWorkerJobParams{
			ResultJson: resultJSON, CompletedAt: db.NullString(completedAt),
			ID: id, ClaimToken: db.NullString(claimToken),
		})
	}
	if err != nil {
		return JobCompletion{}, err
	}
	if n == 0 {
		return JobCompletion{}, nil
	}
	attemptStatus := "succeeded"
	if suspended {
		attemptStatus = "suspended"
	}
	attemptRows, err := q.CompleteWorkerAttempt(ctx, db.CompleteWorkerAttemptParams{
		Status: attemptStatus, Error: "", FailureJson: sql.NullString{},
		CompletedAt: db.NullString(completedAt), WorkerJobID: id, ClaimToken: claimToken,
	})
	if err != nil {
		return JobCompletion{}, err
	}
	if attemptRows != 1 {
		return JobCompletion{}, fmt.Errorf("running worker %s missing active attempt", id)
	}
	var next settlementOutcome
	curJob, curErr := q.GetWorkerJob(ctx, id)
	if curErr != nil {
		return JobCompletion{}, curErr
	}
	alreadyOrphaned := api.WorkerMergeStatus(strings.TrimSpace(db.StringFromNull(curJob.MergeStatus))) == api.WorkerMergeStatusOrphaned
	if alreadyOrphaned {
		mergeStatus = api.WorkerMergeStatusOrphaned
	}
	if suspended {
		if err := owedresults.OpenWorkerTx(ctx, tx, owedresults.KindWorkerQuestion, id); err != nil {
			return JobCompletion{}, err
		}
	} else {
		resultID := uuid.NewString()
		if err := q.InsertWorkerResult(ctx, db.InsertWorkerResultParams{
			ID: resultID, WorkerJobID: id, Status: "complete", ResultJson: resultJSON,
			Error: "", FailureJson: sql.NullString{}, CreatedAt: completedAt, ClaimToken: claimToken,
		}); err != nil {
			return JobCompletion{}, err
		}
		if delivery == deliveryIncluded {
			n, err := q.MarkWorkerResultDelivered(ctx, db.MarkWorkerResultDeliveredParams{
				WorkerJobID: id, OutcomeID: resultID, DeliveredAt: db.NullString(completedAt),
			})
			if err != nil {
				return JobCompletion{}, err
			}
			if n != 1 {
				return JobCompletion{}, fmt.Errorf("worker %s could not acknowledge the included result", id)
			}
		}
		if criteriaOutcomesJSON != "" && criteriaOutcomesJSON != "[]" {
			if _, err := q.RecordWorkerResultCriteriaOutcomes(ctx, db.RecordWorkerResultCriteriaOutcomesParams{
				CriteriaOutcomesJson: criteriaOutcomesJSON, ResultID: resultID,
			}); err != nil {
				return JobCompletion{}, err
			}
		}
		if mergeStatus != api.WorkerMergeStatusPending {
			checkpointID = ""
		}
		if err := endJobTx(ctx, tx, q, questionledgers.WorkerFinish{
			JobID: id, ResultID: resultID, JobStatus: api.WorkerStatusComplete, ResultStatus: result.Status,
			HasOverlay: overlayPath != "", MergeStatus: mergeStatus,
		}); err != nil {
			return JobCompletion{}, err
		}
		next, err = s.settleWorkerRoundTx(ctx, tx, q, id, result, mergeStatus, overlayPath, checkpointID, completedAt)
		if err != nil {
			return JobCompletion{}, err
		}
		if alreadyOrphaned {
			if err := disposeWorkerRound(ctx, q, id, api.WorkerMergeStatusOrphaned, ""); err != nil {
				return JobCompletion{}, err
			}
		}
		if !next.coordinatorKnows {
			if err := owedresults.OpenWorkerTx(ctx, tx, owedresults.KindWorkerResult, id); err != nil {
				return JobCompletion{}, err
			}
		}
	}
	if mergeStatus != "" {
		n, err := q.SetWorkerJobMergeStatus(ctx, db.SetWorkerJobMergeStatusParams{
			MergeStatus: db.NullString(string(mergeStatus)),
			ID:          id,
		})
		if err != nil {
			return JobCompletion{}, err
		}
		if n != 1 {
			return JobCompletion{}, fmt.Errorf("worker %s missing after completion", id)
		}
	}
	if err := s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, id); err != nil {
		return JobCompletion{}, err
	}
	if err := tx.Commit(); err != nil {
		return JobCompletion{}, err
	}
	s.notify()
	return JobCompletion{
		Committed:   true,
		Suspended:   suspended,
		NextJobID:   next.nextJobID,
		NextRound:   next.nextRound,
		NextRefused: next.nextRefused,
	}, nil
}

// FailJob atomically fails the active claim. A non-empty checkpoint is
// the checkpoint the round's branch published; its changes stay pending.
func (s *SQLStore) FailJob(ctx context.Context, claimed *api.WorkerTask, errMsg string, failure *api.WorkerFailure, kept keptChanges, criteriaOutcomesJSON string) (bool, settlementOutcome, error) {
	if claimed == nil || strings.TrimSpace(claimed.ID) == "" || strings.TrimSpace(claimed.ClaimToken) == "" {
		return false, settlementOutcome{}, fmt.Errorf("claimed worker task required")
	}
	failureJSON, err := db.MarshalJSON(failure)
	if err != nil {
		return false, settlementOutcome{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, settlementOutcome{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	completedAt := timelayout.Format(time.Now().UTC())
	result := api.WorkerResult{Status: string(api.WorkerSummaryStatusFailed)}
	var resultJSON sql.NullString
	hasParent, err := q.WorkerJobHasParentSession(ctx, claimed.ID)
	if err != nil {
		return false, settlementOutcome{}, err
	}
	partial := api.WorkerResult{Status: "failed"}
	if hasParent != 0 {
		partial, err = failedAttemptResult(ctx, q, claimed.ID)
		if err != nil {
			return false, settlementOutcome{}, err
		}
	}
	partial.ChangeReport = kept.applyStorageLocations(kept.changes.report(partial.ChangeReport, kept.checkpointID != ""))
	kept.addRecoveryNotice(&partial)
	if hasParent != 0 || partial.ChangeReport != nil {
		resultJSON, err = db.MarshalJSON(partial)
		if err != nil {
			return false, settlementOutcome{}, err
		}
	}
	priorJob, priorErr := q.GetWorkerJob(ctx, claimed.ID)
	if priorErr != nil {
		return false, settlementOutcome{}, priorErr
	}
	alreadyOrphaned := api.WorkerMergeStatus(strings.TrimSpace(db.StringFromNull(priorJob.MergeStatus))) == api.WorkerMergeStatusOrphaned
	n, err := q.FailWorkerJob(ctx, db.FailWorkerJobParams{
		PartialResult:  resultJSON,
		Error:          db.NullString(errMsg),
		FailureJson:    failureJSON,
		CompletedAt:    sql.NullString{String: completedAt, Valid: true},
		KeptCheckpoint: kept.checkpointID,
		ID:             claimed.ID,
		ClaimToken:     db.NullString(claimed.ClaimToken),
	})
	if err != nil || n != 1 {
		return n == 1, settlementOutcome{}, err
	}
	attemptRows, err := q.CompleteWorkerAttempt(ctx, db.CompleteWorkerAttemptParams{
		Status: "terminal_failed", Error: errMsg, FailureJson: failureJSON,
		CompletedAt: sql.NullString{String: completedAt, Valid: true},
		WorkerJobID: claimed.ID, ClaimToken: claimed.ClaimToken,
	})
	if err != nil {
		return false, settlementOutcome{}, err
	}
	if attemptRows != 1 {
		return false, settlementOutcome{}, fmt.Errorf("running worker %s missing active attempt", claimed.ID)
	}
	resultID := uuid.NewString()
	if err := q.InsertWorkerResult(ctx, db.InsertWorkerResultParams{
		ID: resultID, WorkerJobID: claimed.ID, Status: "failed",
		ResultJson: resultJSON, Error: errMsg, FailureJson: failureJSON,
		CreatedAt: completedAt, ClaimToken: claimed.ClaimToken,
	}); err != nil {
		return false, settlementOutcome{}, err
	}
	if criteriaOutcomesJSON != "" && criteriaOutcomesJSON != "[]" {
		if _, err := q.RecordWorkerResultCriteriaOutcomes(ctx, db.RecordWorkerResultCriteriaOutcomesParams{
			CriteriaOutcomesJson: criteriaOutcomesJSON, ResultID: resultID,
		}); err != nil {
			return false, settlementOutcome{}, err
		}
	}
	var mergeStatus api.WorkerMergeStatus
	if kept.checkpointID != "" {
		mergeStatus = api.WorkerMergeStatusPending
	}
	if err := endJobTx(ctx, tx, q, questionledgers.WorkerFinish{
		JobID: claimed.ID, ResultID: resultID, JobStatus: api.WorkerStatusFailed, ResultStatus: partial.Status, MergeStatus: settledMergeStatus(kept.checkpointID, alreadyOrphaned),
	}); err != nil {
		return false, settlementOutcome{}, err
	}
	next, err := s.settleWorkerRoundTx(ctx, tx, q, claimed.ID, result, mergeStatus, "", kept.checkpointID, completedAt)
	if err != nil {
		return false, settlementOutcome{}, err
	}
	if alreadyOrphaned {
		if _, err := q.SetWorkerJobMergeStatus(ctx, db.SetWorkerJobMergeStatusParams{
			MergeStatus: db.NullString(string(api.WorkerMergeStatusOrphaned)), ID: claimed.ID,
		}); err != nil {
			return false, settlementOutcome{}, err
		}
		if err := disposeWorkerRound(ctx, q, claimed.ID, api.WorkerMergeStatusOrphaned, ""); err != nil {
			return false, settlementOutcome{}, err
		}
	}
	if err := owedresults.OpenWorkerTx(ctx, tx, owedresults.KindWorkerResult, claimed.ID); err != nil {
		return false, settlementOutcome{}, err
	}
	if err := s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, claimed.ID); err != nil {
		return false, settlementOutcome{}, err
	}
	if err := tx.Commit(); err != nil {
		return false, settlementOutcome{}, err
	}
	s.notify()
	return true, next, nil
}

// endJobTx closes what a job that ends leaves open, its question and its waits,
// and records how it finished. Every transition to a terminal status runs it in
// the transaction that writes the status.
func endJobTx(ctx context.Context, tx *sql.Tx, q *db.Queries, finish questionledgers.WorkerFinish) error {
	now := time.Now().UTC()
	if err := questionledgers.ClearDecisionsOfJobTx(ctx, tx, finish.JobID, now); err != nil {
		return err
	}
	if err := q.DeleteWorkerDecisionByJob(ctx, finish.JobID); err != nil {
		return err
	}
	if err := owedresults.WithdrawQuestionTx(ctx, tx, finish.JobID); err != nil {
		return err
	}
	at := timelayout.Format(now)
	if _, err := q.CancelWorkerWaitLeases(ctx, db.CancelWorkerWaitLeasesParams{
		UpdatedAt: at, ResolvedAt: db.NullString(at), WorkerJobID: db.NullString(finish.JobID),
	}); err != nil {
		return err
	}
	return questionledgers.RecordWorkerFinishedTx(ctx, tx, finish)
}

// RetryJob closes one attempt and makes its semantic job ready again: pending,
// or held while a pause holds its run (workerstate.HeldByPause).
func (s *SQLStore) RetryJob(ctx context.Context, claimed *api.WorkerTask, errMsg string, failure *api.WorkerFailure) (bool, error) {
	if claimed == nil || strings.TrimSpace(claimed.ID) == "" || strings.TrimSpace(claimed.ClaimToken) == "" {
		return false, fmt.Errorf("claimed worker task required")
	}
	failureJSON, err := db.MarshalJSON(failure)
	if err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	rows, err := q.RetryWorkerJob(ctx, db.RetryWorkerJobParams{
		Error: db.NullString(errMsg), FailureJson: failureJSON,
		ID: claimed.ID, ClaimToken: db.NullString(claimed.ClaimToken),
	})
	if err != nil || rows != 1 {
		return rows == 1, err
	}
	completedAt := timelayout.Format(time.Now().UTC())
	attemptRows, err := q.CompleteWorkerAttempt(ctx, db.CompleteWorkerAttemptParams{
		Status: "retryable_failed", Error: errMsg, FailureJson: failureJSON,
		CompletedAt: sql.NullString{String: completedAt, Valid: true},
		WorkerJobID: claimed.ID, ClaimToken: claimed.ClaimToken,
	})
	if err != nil {
		return false, err
	}
	if attemptRows != 1 {
		return false, fmt.Errorf("running worker %s missing active attempt", claimed.ID)
	}
	if err := s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, claimed.ID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	s.notify()
	return true, nil
}

// ParkJob closes the active attempt without completing the semantic job.
func (s *SQLStore) ParkJob(ctx context.Context, claimed *api.WorkerTask) (bool, error) {
	if claimed == nil || strings.TrimSpace(claimed.ID) == "" || strings.TrimSpace(claimed.ClaimToken) == "" {
		return false, fmt.Errorf("claimed worker task required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := timelayout.Format(time.Now().UTC())
	q := s.queries.WithTx(tx)
	rows, err := q.ParkWorkerJob(ctx, db.ParkWorkerJobParams{
		ID: claimed.ID, ClaimToken: sql.NullString{String: claimed.ClaimToken, Valid: true},
	})
	if err != nil {
		return false, err
	}
	if rows != 1 {
		return false, nil
	}
	attemptRows, err := q.SuspendWorkerAttempt(ctx, db.SuspendWorkerAttemptParams{
		CompletedAt: sql.NullString{String: now, Valid: true},
		WorkerJobID: claimed.ID, ClaimToken: claimed.ClaimToken,
	})
	if err != nil {
		return false, err
	}
	if attemptRows != 1 {
		return false, fmt.Errorf("running worker %s missing active attempt", claimed.ID)
	}
	if err := s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, claimed.ID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	s.notify()
	return true, nil
}

// Keep the job and its recorded result identical within the caller's transaction.
func amendResultTx(ctx context.Context, q *db.Queries, id string, amend func(*api.WorkerResult) bool) (bool, error) {
	job, err := q.GetWorkerJob(ctx, id)
	if err != nil {
		return false, err
	}
	var result api.WorkerResult
	if err := db.UnmarshalJSON(job.ResultJson, &result); err != nil {
		return false, fmt.Errorf("read the result of worker %s: %w", id, err)
	}
	if !amend(&result) {
		return false, nil
	}
	resultJSON, err := db.MarshalJSON(result)
	if err != nil {
		return false, err
	}
	if err := q.AmendWorkerJobResult(ctx, db.AmendWorkerJobResultParams{ResultJson: resultJSON, ID: id}); err != nil {
		return false, err
	}
	if err := q.AmendWorkerResult(ctx, db.AmendWorkerResultParams{ResultJson: resultJSON, WorkerJobID: id}); err != nil {
		return false, err
	}
	return true, nil
}

// saveWorkspaceChangesTx ends what earlier results say about changes that only a workspace holds, now that
// a round of it is recorded with a checkpoint, which holds everything in there.
func (s *SQLStore) saveWorkspaceChangesTx(ctx context.Context, tx *sql.Tx, workspaceRoot string) error {
	name := filepath.Base(filepath.Clean(workspaceRoot))
	q := s.queries.WithTx(tx)
	jobs, err := q.ListWorkerJobsWithChangesInWorkspace(ctx, name)
	if err != nil {
		return fmt.Errorf("find results with changes in workspace %s: %w", name, err)
	}
	for _, id := range jobs {
		if _, err := amendResultTx(ctx, q, id, func(result *api.WorkerResult) bool {
			result.ChangeReport.ChangesInWorkspace = ""
			return true
		}); err != nil {
			return err
		}
		if err := s.emitJobTx(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// amendRemovedWorkspaceChangesTx updates results that named workspaceRoot when
// that folder is removed, recording the recovery folder only when rec holds
// preserved bytes.
func (s *SQLStore) amendRemovedWorkspaceChangesTx(ctx context.Context, tx *sql.Tx, workspaceRoot string, rec *recovery.InterruptedWorkingRecord) error {
	name := filepath.Base(filepath.Clean(workspaceRoot))
	q := s.queries.WithTx(tx)
	jobs, err := q.ListWorkerJobsWithChangesInWorkspace(ctx, name)
	if err != nil {
		return fmt.Errorf("find results with changes in workspace %s: %w", name, err)
	}
	for _, id := range jobs {
		if _, err := amendResultTx(ctx, q, id, func(result *api.WorkerResult) bool {
			result.ChangeReport.ChangesInWorkspace = ""
			if rec != nil {
				result.ChangeReport.ChangesInRecoveryFolder = true
				for _, p := range rec.AffectedPaths {
					if p.Rel != "" && !slices.Contains(result.ChangeReport.ChangedPaths, p.Rel) {
						result.ChangeReport.ChangedPaths = append(result.ChangeReport.ChangedPaths, p.Rel)
					}
				}
			}
			return true
		}); err != nil {
			return err
		}
		if err := s.emitJobTx(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}
