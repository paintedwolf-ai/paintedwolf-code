package worker

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/lycaon/lycaon/internal/timelayout"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// Complete commits the result only while the claim remains current.
func (q *SQLQueue) Complete(ctx context.Context, claimed *api.WorkerTask, result api.WorkerResult) (bool, error) {
	return admitWorkerTransition(ctx, q, claimed, func() (bool, error) {
		return q.completeAdmitted(ctx, claimed, result)
	})
}

func (q *SQLQueue) completeAdmitted(ctx context.Context, claimed *api.WorkerTask, result api.WorkerResult) (bool, error) {
	if claimed == nil || strings.TrimSpace(claimed.ID) == "" || strings.TrimSpace(claimed.ClaimToken) == "" {
		return false, fmt.Errorf("claimed worker task required")
	}
	if _, declared := result.DeclaredStatus(); !declared {
		result = undeclaredStatusResult(result)
	}
	prepared, err := q.Branches.prepareCompletion(ctx, claimed, result)
	if err != nil {
		return false, err
	}
	task, mergeStatus, teardown := prepared.task, prepared.mergeStatus, prepared.teardown
	overlayPath, checkpointID := prepared.overlayPath, prepared.checkpointID
	if result.ChangeReport == nil && result.Status != string(api.WorkerSummaryStatusNeedsDecision) {
		changed, err := q.Branches.resultChangedPaths(ctx, task, checkpointID, overlayPath)
		if err != nil {
			q.Branches.discardOverlay(ctx, overlayPath)
			return false, err
		}
		result.ChangeReport = &api.WorkerChangeReport{
			ChangedPaths:   append([]string(nil), changed...),
			WorkspaceDirty: len(changed) > 0,
		}
	}
	jobID := claimed.ID
	criteriaJSON := q.evaluateRoundCriteria(ctx, task, result.Status != string(api.WorkerSummaryStatusNeedsDecision), result.Summary, result.ChangeReport)
	completion, err := q.store.CompleteJob(ctx, jobID, result, claimed.ClaimToken, mergeStatus, teardown, overlayPath, checkpointID, criteriaJSON)
	if err != nil || !completion.Committed || completion.Suspended {
		q.Branches.discardOverlay(ctx, overlayPath)
	}
	if err != nil || !completion.Committed {
		return false, err
	}
	if teardown && !completion.Suspended {
		q.Branches.destroyWorkerWorkspace(ctx, task)
	}
	q.changes.byID(ctx, jobID)
	if completion.NextJobID != "" {
		q.changes.byID(ctx, completion.NextJobID)
	}
	if !completion.Suspended {
		notifyRoundSettled(ctx, q, task)
	}
	q.outcomes.raise()
	return true, nil
}

// resultChangedPaths lists the files a round changed since the worker's previous result.
func (b *BranchService) resultChangedPaths(ctx context.Context, task *api.WorkerTask, checkpointID, overlayPath string) ([]string, error) {
	roots := b.rootRefs(ctx, task)
	if strings.TrimSpace(checkpointID) != "" {
		return session.CheckpointChangedPaths(task, roots, checkpointID)
	}
	if strings.TrimSpace(overlayPath) != "" {
		return session.InspectOverlayChanges(ctx, task, roots, "")
	}
	return nil, nil
}

// WorkerResultStatusMissingCode settles a result that declares no settlement
// status. Its copy and properties live in the policy document of the same ID.
const WorkerResultStatusMissingCode = "WORKER_RESULT_STATUS_MISSING"

// undeclaredStatusResult settles a result without a recognized status as
// failed. Only host-observed changes carry over; the worker's report stays on
// its child session.
func undeclaredStatusResult(result api.WorkerResult) api.WorkerResult {
	return api.WorkerResult{
		Status:       string(api.WorkerSummaryStatusFailed),
		HintCode:     WorkerResultStatusMissingCode,
		ChangeReport: result.ChangeReport,
	}
}

// Fail commits a failure only while the claim remains current.
func (q *SQLQueue) Fail(ctx context.Context, claimed *api.WorkerTask, runErr error) (bool, error) {
	return admitWorkerTransition(ctx, q, claimed, func() (bool, error) {
		return q.failAdmitted(ctx, claimed, runErr)
	})
}

func (q *SQLQueue) failAdmitted(ctx context.Context, claimed *api.WorkerTask, runErr error) (bool, error) {
	if claimed == nil || strings.TrimSpace(claimed.ID) == "" || strings.TrimSpace(claimed.ClaimToken) == "" {
		return false, fmt.Errorf("claimed worker task required")
	}
	// An attempt that lost its claim shares its branch with the one that replaced it, so it must not
	// publish from it. Renewing asks and holds the claim until the failure commits.
	var current bool
	err := q.Branches.retryOnFullDisk(func() (err error) {
		current, err = q.store.RenewClaim(ctx, claimed.ID, claimed.ClaimToken)
		return err
	})
	if err != nil || !current {
		return false, err
	}
	msg, failure, _ := executionFailure(q.failureCatalog, runErr)
	task := claimed
	if strings.TrimSpace(task.WorkspaceRoot) == "" {
		if loaded, ok := q.store.getTask(ctx, claimed.ID); ok && loaded != nil {
			loaded.ClaimToken = claimed.ClaimToken
			task = loaded
		}
	}
	kept, err := q.Branches.keepChanges(ctx, task)
	if err != nil {
		return false, err
	}
	criteriaJSON := q.evaluateRoundCriteria(ctx, task, false, "", nil)
	reported := q.Branches.failedChanges(ctx, task, kept)
	var won bool
	var next settlementOutcome
	err = q.Branches.retryOnFullDisk(func() (err error) {
		won, next, err = q.store.FailJob(ctx, claimed, msg, failure, reported, kept.checkpointID, criteriaJSON)
		return err
	})
	if err != nil {
		return false, err
	}
	if !won {
		return false, nil
	}
	if task != nil && kept.checkpointID == "" {
		q.Branches.destroyWorkerWorkspace(ctx, task)
	}
	q.changes.byID(ctx, claimed.ID)
	if next.nextJobID != "" {
		q.changes.byID(ctx, next.nextJobID)
	}
	notifyRoundSettled(ctx, q, task)
	q.outcomes.raise()
	return true, nil
}

// Retry records the failed attempt and keeps the child/workspace for resume.
func (q *SQLQueue) Retry(ctx context.Context, claimed *api.WorkerTask, runErr error) (bool, error) {
	return admitWorkerTransition(ctx, q, claimed, func() (bool, error) {
		return q.retryAdmitted(ctx, claimed, runErr)
	})
}

func (q *SQLQueue) retryAdmitted(ctx context.Context, claimed *api.WorkerTask, runErr error) (bool, error) {
	if claimed == nil || strings.TrimSpace(claimed.ID) == "" || strings.TrimSpace(claimed.ClaimToken) == "" {
		return false, fmt.Errorf("claimed worker task required")
	}
	msg, failure, outage := executionFailure(q.failureCatalog, runErr)
	if outage {
		spent, _, err := q.reads.AttemptsSpent(ctx, claimed.ID)
		if err != nil {
			return false, err
		}
		failure.RetryNotBeforeMs = q.store.now().Add(outagePause(claimed, spent, runErr)).UnixMilli()
	}
	won, err := q.store.RetryJob(ctx, claimed, msg, failure)
	if err != nil || !won {
		return won, err
	}
	q.changes.byID(ctx, claimed.ID)
	q.NotifyRunnable()
	return true, nil
}

func (q *SQLQueue) Park(ctx context.Context, claimed *api.WorkerTask) (bool, error) {
	return admitWorkerTransition(ctx, q, claimed, func() (bool, error) {
		return q.parkAdmitted(ctx, claimed)
	})
}

func (q *SQLQueue) parkAdmitted(ctx context.Context, claimed *api.WorkerTask) (bool, error) {
	won, err := q.store.ParkJob(ctx, claimed)
	if err == nil && won {
		q.changes.byID(ctx, claimed.ID)
	}
	return won, err
}

// ResumeReadyWaits atomically expires deadlines and makes every resolved worker runnable.
func (q *SQLQueue) ResumeReadyWaits(ctx context.Context) (int, error) {
	now := timelayout.Format(time.Now().UTC())
	tx, err := q.store.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	queries := q.store.queries.WithTx(tx)
	if _, err := queries.ExpireWorkerWaitLeases(ctx, db.ExpireWorkerWaitLeasesParams{
		UpdatedAt: now, ResolvedAt: sql.NullString{String: now, Valid: true}, ExpiredBefore: sql.NullString{String: now, Valid: true},
	}); err != nil {
		return 0, err
	}
	ready, err := queries.ListReadyWaitingWorkerJobIDs(ctx)
	if err != nil {
		return 0, err
	}
	jobIDs := make([]string, 0, len(ready))
	for _, value := range ready {
		if jobID := db.StringFromNull(value); jobID != "" {
			jobIDs = append(jobIDs, jobID)
		}
	}
	for _, jobID := range jobIDs {
		changed, err := queries.ResumeWaitingWorkerJob(ctx, jobID)
		if err != nil {
			return 0, err
		}
		if changed == 1 {
			if err := q.store.jobs.EnqueueJobEventTx(ctx, tx, q.store.outbox, jobID); err != nil {
				return 0, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if len(jobIDs) > 0 {
		q.NotifyRunnable()
	}
	return len(jobIDs), nil
}

// hasLayeredOverlayDivergence answers from a branch's view when it has one: whether the worker changed
// anything since the last checkpoint a result holds (or lane base), whether a previous checkpoint exists
// on the lane, and whether the view could answer.
func hasLayeredOverlayDivergence(ctx context.Context, task *api.WorkerTask, settled workspace.SettledCheckpoint) (diverges, hasPrevCP, handled bool) {
	if task == nil || strings.TrimSpace(task.WorkspaceRoot) == "" {
		return false, false, false
	}
	if changed, prev, ok, err := workspace.HasBranchChangesSinceCheckpoint(ctx, task.WorkspaceRoot, settled); ok {
		return err != nil || changed, prev, true
	}
	paths, ok, err := workspace.OverlayWorkspaceDivergencePaths(ctx, task.WorkspaceRoot)
	if !ok {
		return false, false, false
	}
	if err != nil || len(paths) > 0 {
		return true, false, true
	}
	gitDiverged, gitErr := workspace.BranchHasPrivateGitDivergence(ctx, task.WorkspaceRoot)
	return gitErr != nil || gitDiverged, false, true
}

func (q *SQLQueue) evaluateRoundCriteria(
	ctx context.Context,
	task *api.WorkerTask,
	jobComplete bool,
	summary string,
	report *api.WorkerChangeReport,
) string {
	if task == nil {
		return ""
	}
	q.mu.Lock()
	eval := q.criteriaEvaluator
	q.mu.Unlock()
	if eval == nil {
		return ""
	}
	roots := q.Branches.rootRefs(ctx, task)
	var diverged []string
	if strings.TrimSpace(task.WorkspaceRoot) != "" {
		paths, handled, err := workspace.OverlayWorkspaceDivergencePaths(ctx, task.WorkspaceRoot)
		if !handled {
			paths, err = session.OverlayWorkspaceDivergencePaths(ctx, task, roots)
		}
		if err != nil {
			workerWorkspaceLog.Warn("round settles without criteria outcomes", "job_id", task.ID, "error", err)
			return ""
		}
		diverged = paths
	}
	projectDir := strings.TrimSpace(task.WorkspacePath)
	if projectDir == "" {
		if refs := roots; len(refs) > 0 {
			projectDir = strings.TrimSpace(refs[0].Path)
		}
	}
	return eval(ctx, task, projectDir, jobComplete, summary, diverged, report)
}

func notifyRoundSettled(ctx context.Context, q *SQLQueue, task *api.WorkerTask) {
	if task == nil || strings.TrimSpace(task.ParentSessionID) == "" {
		return
	}
	q.mu.Lock()
	onSettled := q.onRoundSettled
	q.mu.Unlock()
	if onSettled != nil {
		onSettled(ctx, task.ParentSessionID)
	}
}

// MarkOutcomeDelivered records that a settled round's outcome reached its
// coordinator.
func (q *SQLQueue) MarkOutcomeDelivered(ctx context.Context, jobID string) error {
	return q.store.MarkOutcomeDelivered(ctx, jobID)
}
