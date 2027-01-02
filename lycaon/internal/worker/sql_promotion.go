package worker

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// SetMergeStatuses commits a related overlay state transition atomically.
func (s *SQLStore) SetMergeStatuses(ctx context.Context, updates []MergeStatusUpdate) error {
	return s.inTx(ctx, func(q *db.Queries, tx *sql.Tx) error {
		seen := make(map[string]struct{}, len(updates))
		for _, update := range updates {
			if err := api.ValidateWorkerMergeStatus(update.Status); err != nil {
				return err
			}
			jobID := strings.TrimSpace(update.JobID)
			if jobID == "" {
				return fmt.Errorf("merge status job id required")
			}
			if _, exists := seen[jobID]; exists {
				return fmt.Errorf("duplicate merge status update for %s", jobID)
			}
			seen[jobID] = struct{}{}
			worker, err := q.GetWorkerJob(ctx, jobID)
			if err != nil {
				return err
			}
			if update.ClaimToken != "" {
				if err := releaseMergeClaim(ctx, q, jobID, update.ClaimToken); err != nil {
					return err
				}
			}
			if err := setWorkerMergeStatus(ctx, q, jobID, worker.MergeStatus, update.Status); err != nil {
				return err
			}
			if err := settleMergedRound(ctx, q, worker, update.Status); err != nil {
				return err
			}
			if err := s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, jobID); err != nil {
				return err
			}
		}
		return nil
	})
}

// setWorkerMergeStatus replaces a live status. Only a result that was not yet
// delivered has none, and it can only be orphaned.
func setWorkerMergeStatus(ctx context.Context, q *db.Queries, jobID string, stored sql.NullString, status api.WorkerMergeStatus) error {
	var n int64
	var err error
	if status == api.WorkerMergeStatusOrphaned && strings.TrimSpace(db.StringFromNull(stored)) == "" {
		n, err = q.SetWorkerJobMergeStatus(ctx, db.SetWorkerJobMergeStatusParams{MergeStatus: db.NullString(string(status)), ID: jobID})
	} else {
		n, err = q.SetLiveWorkerJobMergeStatus(ctx, db.SetLiveWorkerJobMergeStatusParams{MergeStatus: db.NullString(string(status)), ID: jobID})
	}
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("worker %s not found for merge status update", jobID)
	}
	return nil
}

// settleMergedRound carries a new merge status of a job to its worker's result
// and to the reservations its changes held.
func settleMergedRound(ctx context.Context, q *db.Queries, job db.WorkerJobs, status api.WorkerMergeStatus) error {
	if err := disposeWorkerRound(ctx, q, job.ID, status, ""); err != nil {
		return err
	}
	if !mergeStatusTerminal(status) || !job.ParentSessionID.Valid {
		return nil
	}
	return q.DeleteAgentCallReservations(ctx, db.DeleteAgentCallReservationsParams{SessionID: job.ParentSessionID, Agent: job.ID})
}

// ReadableJob reads a job, a damaged one as far as it can be read.
func (s *SQLStore) ReadableJob(ctx context.Context, jobID string) (*api.WorkerTask, error) {
	row, err := s.queries.GetWorkerJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	task, _, err := jobstate.ReadableTask(s.jobs.FromRow(ctx, s.db, row))
	return task, err
}

// DiscardUnreadable gives up the changes of an ended job that cannot be read.
// It refuses a job that can be read again or whose changes are decided.
func (s *SQLStore) DiscardUnreadable(ctx context.Context, jobID string) error {
	return s.inTx(ctx, func(q *db.Queries, tx *sql.Tx) error {
		row, err := q.GetWorkerJob(ctx, jobID)
		if err != nil {
			return err
		}
		job, _, err := jobstate.ReadableTask(s.jobs.FromRow(ctx, tx, row))
		if err != nil {
			return err
		}
		if !job.HasUnreadableChange() {
			return fmt.Errorf("worker job %s has no unreadable changes to discard", jobID)
		}
		if _, err := q.SetWorkerJobMergeStatus(ctx, db.SetWorkerJobMergeStatusParams{
			MergeStatus: db.NullString(string(api.WorkerMergeStatusOrphaned)), ID: jobID,
		}); err != nil {
			return err
		}
		if err := settleMergedRound(ctx, q, row, api.WorkerMergeStatusOrphaned); err != nil {
			return err
		}
		return s.emitReadableJobTx(ctx, tx, jobID)
	})
}

// WorkerBusy reports whether the job's worker has a later round that has not settled.
func (s *SQLStore) WorkerBusy(ctx context.Context, jobID string) (bool, error) {
	running, err := s.queries.CountWorkerLaterUnsettledRounds(ctx, jobID)
	return running > 0, err
}

// CommitPromotion finalizes one landed promotion under its lease.
func (s *SQLStore) CommitPromotion(ctx context.Context, jobID, claimToken string, commit PromotionCommit) error {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return nil
	}
	if s == nil || s.db == nil {
		return fmt.Errorf("worker store not configured")
	}
	if err := validatePromotionCommit(jobID, commit); err != nil {
		return err
	}
	plan := commit.Plan
	var prepared sourceledger.PreparedRecording
	if len(commit.Records) > 0 {
		if commit.Recorder == nil {
			return fmt.Errorf("promotion source recorder required")
		}
		var err error
		prepared, err = commit.Recorder.Prepare(ctx, commit.Records)
		if err != nil {
			return err
		}
		defer prepared.Close()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	worker, err := q.GetWorkerJob(ctx, jobID)
	if err != nil {
		return err
	}
	mergeStatus := api.WorkerMergeStatus(db.StringFromNull(worker.MergeStatus))
	if mergeStatus == api.WorkerMergeStatusMerged {
		if plan.Empty() {
			return nil
		}
		existingID, lookupErr := q.GetLandedChangeIDByWorkerJobID(ctx, jobID)
		if lookupErr != nil {
			return fmt.Errorf("merged worker %s is missing its landed change: %w", jobID, lookupErr)
		}
		if existingID != plan.ID {
			return fmt.Errorf("landed change identity mismatch for worker %s", jobID)
		}
		return nil
	}
	if mergeStatus != api.WorkerMergeStatusApplying || db.StringFromNull(worker.MergeClaimToken) != claimToken {
		return fmt.Errorf("worker %s is not applying under this claim", jobID)
	}
	if worker.ParentSessionID.Valid {
		if err := q.DeleteAgentCallReservations(ctx, db.DeleteAgentCallReservationsParams{
			SessionID: worker.ParentSessionID, Agent: jobID,
		}); err != nil {
			return err
		}
	}

	if !plan.Empty() {
		existingID, lookupErr := q.GetLandedChangeIDByWorkerJobID(ctx, jobID)
		switch {
		case lookupErr == nil:
			if existingID != plan.ID {
				return fmt.Errorf("landed change identity mismatch for worker %s", jobID)
			}
		case !db.IsNoRows(lookupErr):
			return lookupErr
		default:
			if err := insertLandedChangeTx(ctx, tx, plan); err != nil {
				return err
			}
		}
	}
	if commit.Documents != nil {
		if err := commit.Documents.CommitTx(ctx, tx); err != nil {
			return fmt.Errorf("commit promoted editor documents: %w", err)
		}
	}
	if prepared != nil {
		if _, err := prepared.CommitTx(ctx, tx); err != nil {
			return err
		}
	}
	delivery, err := sourcefeed.EmitBatchTx(ctx, tx, commit.Changes)
	if err != nil {
		return err
	}
	for _, update := range commit.ChildStatuses {
		n, err := q.SetLiveWorkerJobMergeStatus(ctx, db.SetLiveWorkerJobMergeStatusParams{
			MergeStatus: db.NullString(string(update.Status)), ID: strings.TrimSpace(update.JobID),
		})
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("child overlay %s missing during promotion", update.JobID)
		}
		if err := s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, update.JobID); err != nil {
			return err
		}
	}

	n, err := q.SetWorkerJobMergedFromApplying(ctx, db.SetWorkerJobMergedFromApplyingParams{
		ID:         jobID,
		ClaimToken: db.NullString(claimToken),
	})
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("worker %s is not applying under this claim", jobID)
	}
	if err := disposeWorkerRound(ctx, q, jobID, api.WorkerMergeStatusMerged, plan.ID); err != nil {
		return err
	}
	for _, carried := range commit.Carried {
		if err := landCarriedResult(ctx, q, carried, plan.ID); err != nil {
			return err
		}
		if err := s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, carried); err != nil {
			return err
		}
	}
	if err := s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, jobID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notify()
	delivery.DeliverCommitted()
	return nil
}

func validatePromotionCommit(jobID string, commit PromotionCommit) error {
	plan := commit.Plan
	if !plan.Empty() {
		if strings.TrimSpace(plan.ID) == "" {
			return fmt.Errorf("landed change id required")
		}
		if plan.WorkerJobID != jobID {
			return fmt.Errorf("landed change worker %q does not match %q", plan.WorkerJobID, jobID)
		}
		if strings.TrimSpace(plan.CanonicalPath) == "" {
			return fmt.Errorf("landed change canonical path required")
		}
		if !plan.Required && strings.TrimSpace(plan.ScanID) != "" {
			return fmt.Errorf("optional landed change cannot carry a scan id")
		}
	}
	childIDs := make(map[string]struct{}, len(commit.ChildStatuses)+len(commit.Carried))
	for _, carried := range commit.Carried {
		childIDs[carried] = struct{}{}
	}
	for _, update := range commit.ChildStatuses {
		childID := strings.TrimSpace(update.JobID)
		if childID == "" || childID == jobID {
			return fmt.Errorf("invalid promotion child overlay %q", childID)
		}
		if _, duplicate := childIDs[childID]; duplicate {
			return fmt.Errorf("duplicate promotion child overlay %s", childID)
		}
		childIDs[childID] = struct{}{}
		if !update.Status.IsUnclaimed() {
			return fmt.Errorf("invalid promotion child status %q", update.Status)
		}
	}
	return nil
}

func mergeStatusTerminal(status api.WorkerMergeStatus) bool {
	switch status {
	case api.WorkerMergeStatusMerged, api.WorkerMergeStatusRejected,
		api.WorkerMergeStatusOrphaned, api.WorkerMergeStatusAborted:
		return true
	case api.WorkerMergeStatusApplying, api.WorkerMergeStatusPending, api.WorkerMergeStatusRebasing:
	}
	return false
}

// disposeWorkerRound records on a worker round's result what a merge status
// did to its changes. Rejecting a result accounts for it, since its
// deliverable stays open; a landing does not, and an orphaned result lost its
// changes with the result it was built on, or with its folder. Jobs that run no worker round are
// untouched.
func disposeWorkerRound(ctx context.Context, q *db.Queries, jobID string, status api.WorkerMergeStatus, landedChangeID string) error {
	now := db.NullString(timelayout.Format(time.Now().UTC()))
	params := db.DisposeWorkerResultsByJobParams{
		JobID: jobID, OperationID: "merge_status:" + jobID + ":" + string(status), ChangedAt: now,
	}
	switch status {
	case api.WorkerMergeStatusMerged:
		params.ChangeState, params.LandedChangeID = "landed", db.NullString(landedChangeID)
	case api.WorkerMergeStatusRejected:
		params.ChangeState, params.AccountedAt = "rejected", now
	case api.WorkerMergeStatusOrphaned:
		params.ChangeState = "rejected"
	case api.WorkerMergeStatusAborted, api.WorkerMergeStatusApplying, api.WorkerMergeStatusPending, api.WorkerMergeStatusRebasing, "":
		return nil
	default:
		return fmt.Errorf("unknown worker merge status %q", status)
	}
	_, err := q.DisposeWorkerResultsByJob(ctx, params)
	return err
}

// landCarriedResult records that a landing brought in the changes of a result it was built on.
func landCarriedResult(ctx context.Context, q *db.Queries, jobID, landedChangeID string) error {
	n, err := q.SetLiveWorkerJobMergeStatus(ctx, db.SetLiveWorkerJobMergeStatusParams{
		MergeStatus: db.NullString(string(api.WorkerMergeStatusMerged)), ID: jobID,
	})
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("carried result %s is no longer pending", jobID)
	}
	worker, err := q.GetWorkerJob(ctx, jobID)
	if err != nil {
		return err
	}
	if worker.ParentSessionID.Valid {
		if err := q.DeleteAgentCallReservations(ctx, db.DeleteAgentCallReservationsParams{SessionID: worker.ParentSessionID, Agent: jobID}); err != nil {
			return err
		}
	}
	return disposeWorkerRound(ctx, q, jobID, api.WorkerMergeStatusMerged, landedChangeID)
}
