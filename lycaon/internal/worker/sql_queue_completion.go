package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/timelayout"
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
	// An attempt that lost its claim shares its workspace with the one that replaced it, so it must not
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
		loaded, ok, err := q.store.readTask(ctx, claimed.ID)
		if err != nil {
			return false, fmt.Errorf("read worker %s to keep its changes: %w", claimed.ID, err)
		}
		if ok {
			loaded.ClaimToken = claimed.ClaimToken
			task = loaded
		}
	}
	kept, err := q.Branches.keepChanges(ctx, task)
	if err != nil {
		return false, fmt.Errorf("read worker %s to keep its changes: %w", claimed.ID, err)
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
	if kept.checkpointID == "" {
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
		won, err := q.store.ParkJob(ctx, claimed)
		if err == nil && won {
			q.changes.byID(ctx, claimed.ID)
		}
		return won, err
	})
}

// WaitLoop is what holds the endings of waits and the commands parked on them.
type WaitLoop interface {
	// AskAgain asks the store for all it could not take or answer: the endings
	// of waits, and the wakes whose state could not be read.
	AskAgain(ctx context.Context)
	// StopCommands begins to stop the commands these sessions wait for. How
	// each one ended is recorded once it has stopped.
	StopCommands(ctx context.Context, sessionIDs []string)
	// Resumed hears of sessions whose waits are over and whose jobs can run.
	Resumed(ctx context.Context, sessionIDs []string)
}

// SetWaitLoop installs what holds the endings of the waits this queue parks on.
func (q *SQLQueue) SetWaitLoop(loop WaitLoop) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.waitLoop = loop
}

// ResumeReadyWaits asks which waits are over and makes their workers runnable.
// Everything that ends a wait is a state it can read: an ending the wait loop
// holds, a deadline that has passed, an instruction the worker has not been
// shown. A caller that knows of such an event only asks sooner.
func (q *SQLQueue) ResumeReadyWaits(ctx context.Context) (int, error) {
	q.mu.Lock()
	loop := q.waitLoop
	q.mu.Unlock()
	if loop != nil {
		loop.AskAgain(ctx)
	}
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
	stop, err := endInstructedWaits(ctx, tx, queries)
	if err != nil {
		return 0, err
	}
	ready, err := queries.ListReadyWaitingWorkerJobs(ctx)
	if err != nil {
		return 0, err
	}
	resumed := make([]string, 0, len(ready))
	for _, job := range ready {
		changed, err := queries.ResumeWaitingWorkerJob(ctx, job.WorkerJobID)
		if err != nil {
			return 0, err
		}
		if changed == 1 {
			resumed = append(resumed, job.SessionID)
			if err := q.store.jobs.EnqueueJobEventTx(ctx, tx, q.store.outbox, job.WorkerJobID); err != nil {
				return 0, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if loop != nil {
		loop.StopCommands(ctx, stop)
		loop.Resumed(ctx, resumed)
	}
	if len(ready) > 0 {
		q.NotifyRunnable()
	}
	return len(ready), nil
}

// endInstructedWaits ends the wait of each parked worker whose round holds an
// instruction it has not been shown. A command has to stop before its wait can
// end, so the sessions parked on one are returned.
func endInstructedWaits(ctx context.Context, tx *sql.Tx, queries *db.Queries) ([]string, error) {
	parked, err := queries.ListParkedWorkerWaits(ctx)
	if err != nil {
		return nil, err
	}
	var stop []string
	for _, wait := range parked {
		unread, err := queries.HasUnreadRoundInstruction(ctx, wait.WorkerJobID)
		if err != nil {
			return nil, err
		}
		if unread == 0 {
			continue
		}
		lease := awaitstore.Lease{ID: wait.ID}
		if err := json.Unmarshal([]byte(wait.ConditionsJson), &lease.Conditions); err != nil {
			// The other waits are still asked; this one stays as it is.
			workerPollerLog.Warn("a parked wait's conditions cannot be read", "lease_id", wait.ID, "job_id", wait.WorkerJobID, "error", err)
			continue
		}
		if _, command := lease.Program(); command {
			stop = append(stop, wait.SessionID)
			continue
		}
		if _, err := awaitstore.SettleLeaseIn(ctx, tx, wait.ID, "resolved", awaitstore.Condition{Kind: "instruction", Outcome: "received"}); err != nil {
			return nil, err
		}
	}
	return stop, nil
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
