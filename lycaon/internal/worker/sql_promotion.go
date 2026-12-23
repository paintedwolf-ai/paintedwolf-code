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
	"github.com/lycaon/lycaon/pkg/api"
)

// SetMergeStatus records coordinator merge state for a worker branch.
func (s *SQLStore) SetMergeStatus(ctx context.Context, jobID string, status api.WorkerMergeStatus) error {
	if err := api.ValidateWorkerMergeStatus(status); err != nil {
		return err
	}
	jobID = strings.TrimSpace(jobID)
	return s.inTx(ctx, func(q *db.Queries, tx *sql.Tx) error {
		n, err := q.SetWorkerJobMergeStatus(ctx, db.SetWorkerJobMergeStatusParams{
			MergeStatus: db.NullString(string(status)), ID: jobID,
		})
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("worker %s not found for merge status update", jobID)
		}
		return s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, jobID)
	})
}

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
			existingMerge := api.WorkerMergeStatus(strings.TrimSpace(db.StringFromNull(worker.MergeStatus)))
			var n int64
			if update.Status == api.WorkerMergeStatusOrphaned && existingMerge == "" {
				// Not-yet-delivered stacked children have no merge_status yet; orphan them directly.
				n, err = q.SetWorkerJobMergeStatus(ctx, db.SetWorkerJobMergeStatusParams{
					MergeStatus: db.NullString(string(update.Status)), ID: jobID,
				})
			} else {
				n, err = q.SetLiveWorkerJobMergeStatus(ctx, db.SetLiveWorkerJobMergeStatusParams{
					MergeStatus: db.NullString(string(update.Status)), ID: jobID,
				})
			}
			if err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("worker %s not found for merge status update", jobID)
			}
			if err := disposeWorkerRound(ctx, q, jobID, update.Status, ""); err != nil {
				return err
			}
			if mergeStatusTerminal(update.Status) && worker.ParentSessionID.Valid {
				if err := q.DeleteAgentCallReservations(ctx, db.DeleteAgentCallReservationsParams{
					SessionID: worker.ParentSessionID, Agent: jobID,
				}); err != nil {
					return err
				}
			}
			if err := s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, jobID); err != nil {
				return err
			}
		}
		return nil
	})
}

// LaterRounds reports the worker's later rounds carrying this job's changes.
func (s *SQLStore) LaterRounds(ctx context.Context, jobID string) ([]string, bool, error) {
	q := s.queries
	pending, err := q.ListWorkerLaterPendingJobs(ctx, jobID)
	if err != nil {
		return nil, false, err
	}
	running, err := q.CountWorkerLaterUnsettledRounds(ctx, jobID)
	if err != nil {
		return nil, false, err
	}
	return pending, running > 0, nil
}

// RejectedCheckpointAncestor reports whether checkpointID belongs to a rejected
// or orphaned result in sessionID, returning its job ID when so.
func (s *SQLStore) RejectedCheckpointAncestor(ctx context.Context, sessionID, checkpointID string) (string, bool, error) {
	sessionID = strings.TrimSpace(sessionID)
	checkpointID = strings.TrimSpace(checkpointID)
	if sessionID == "" || checkpointID == "" || s == nil || s.queries == nil {
		return "", false, nil
	}
	workers, err := s.queries.ListSessionWorkers(ctx, sessionID)
	if err != nil {
		return "", false, err
	}
	for _, w := range workers {
		rounds, err := s.queries.ListWorkerRounds(ctx, w.ID)
		if err != nil {
			return "", false, err
		}
		for _, r := range rounds {
			if strings.TrimSpace(r.CheckpointID) != checkpointID {
				continue
			}
			job, err := s.queries.GetWorkerJob(ctx, r.JobID)
			if err != nil {
				if db.IsNoRows(err) {
					continue
				}
				return "", false, err
			}
			status := api.WorkerMergeStatus(strings.TrimSpace(db.StringFromNull(job.MergeStatus)))
			if status == api.WorkerMergeStatusRejected || status == api.WorkerMergeStatusOrphaned {
				return r.JobID, true, nil
			}
			disps, err := s.queries.ListWorkerResultDispositions(ctx, w.ID)
			if err != nil {
				return "", false, err
			}
			resultID := strings.TrimSpace(r.ResultID)
			for _, d := range disps {
				if strings.TrimSpace(d.ResultID) == resultID && strings.TrimSpace(d.ChangeState) == "rejected" {
					return r.JobID, true, nil
				}
			}
		}
	}
	return "", false, nil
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
			if err := insertLandedChangeTx(ctx, q, plan); err != nil {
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
	ancestors, err := q.ListWorkerAncestorPendingJobs(ctx, jobID)
	if err != nil {
		return err
	}
	for _, ancestor := range ancestors {
		if err := landAncestorRound(ctx, q, ancestor, plan.ID); err != nil {
			return err
		}
		if err := s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, ancestor); err != nil {
			return err
		}
	}
	if err := s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, jobID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if commit.CarriedJobs != nil && len(ancestors) > 0 {
		*commit.CarriedJobs = append([]string(nil), ancestors...)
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
	childIDs := make(map[string]struct{}, len(commit.ChildStatuses))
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
// deliverable stays open; a landing does not, and an orphaned stacked result
// lost its changes with its parent. Jobs that run no worker round are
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

// landAncestorRound records that a later round of the same worker landed an
// earlier round's changes: its lane carried them forward.
func landAncestorRound(ctx context.Context, q *db.Queries, jobID, landedChangeID string) error {
	n, err := q.SetLiveWorkerJobMergeStatus(ctx, db.SetLiveWorkerJobMergeStatusParams{
		MergeStatus: db.NullString(string(api.WorkerMergeStatusMerged)), ID: jobID,
	})
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("earlier round %s is no longer pending", jobID)
	}
	return disposeWorkerRound(ctx, q, jobID, api.WorkerMergeStatusMerged, landedChangeID)
}
