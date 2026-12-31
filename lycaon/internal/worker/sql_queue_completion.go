package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// Complete commits the result only while the claim remains current.
func (q *SQLQueue) Complete(ctx context.Context, claimed *api.WorkerTask, result api.WorkerResult) (bool, error) {
	return admitWorkerTransition(ctx, q, claimed, func() (bool, error) {
		return q.completeAdmitted(ctx, claimed, result, deliveryPending)
	})
}

// CompleteDelivered settles a result supplied in the initial prompt. It must
// never be visible to the poller as an outstanding notification.
func (q *SQLQueue) CompleteDelivered(ctx context.Context, claimed *api.WorkerTask, result api.WorkerResult) (bool, error) {
	return admitWorkerTransition(ctx, q, claimed, func() (bool, error) {
		return q.completeAdmitted(ctx, claimed, result, deliveryIncluded)
	})
}

func (q *SQLQueue) completeAdmitted(ctx context.Context, claimed *api.WorkerTask, result api.WorkerResult, delivery resultDelivery) (bool, error) {
	if claimed == nil || strings.TrimSpace(claimed.ID) == "" || strings.TrimSpace(claimed.ClaimToken) == "" {
		return false, fmt.Errorf("claimed worker task required")
	}
	if _, declared := result.DeclaredStatus(); !declared {
		result = undeclaredStatusResult(result)
	}
	jobComplete := result.Status != string(api.WorkerSummaryStatusNeedsDecision)
	prepared, err := q.Branches.prepareCompletion(ctx, claimed, jobComplete)
	if err != nil {
		return false, err
	}
	task, mergeStatus, teardown := prepared.task, prepared.mergeStatus, prepared.teardown
	overlayPath, checkpointID := prepared.overlayPath, prepared.checkpointID
	if jobComplete {
		saved := checkpointID != "" || overlayPath != "" || task.WorkspaceOverlayPath != ""
		result.ChangeReport = prepared.changes.report(result.ChangeReport, saved)
	}
	jobID := claimed.ID
	criteriaJSON := q.evaluateRoundCriteria(ctx, task, prepared.changes, jobComplete, result.Summary, result.ChangeReport)
	completion, err := q.store.CompleteJob(ctx, delivery, jobID, result, claimed.ClaimToken, mergeStatus, overlayPath, checkpointID, criteriaJSON)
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
	task, err := q.Branches.settlementTask(ctx, claimed)
	if err != nil {
		return false, err
	}
	kept := keptChanges{changes: RoundChanges{Err: runErr}, unsaved: runErr}
	_, missing := errors.AsType[*workspace.MissingRepositoryError](runErr)
	if !missing {
		kept = q.Branches.keepChanges(ctx, task, true)
	}
	var viewErr *ViewRecoveryError
	if errors.As(runErr, &viewErr) && viewErr.Interrupted != nil {
		applyRecoveryRecord(&kept, viewErr.Interrupted)
	} else if !missing {
		if err := q.Branches.retainUnpublishedEnd(ctx, task, &kept, nil, false); err != nil {
			return false, err
		}
	}
	kept.describe(q.failureCatalog, task.WorkspaceRoot)
	msg, failure, _ := executionFailure(q.failureCatalog, runErr)
	if notice := kept.recoveryNotice(); notice != "" {
		if missing {
			msg, failure = notice, kept.notice
		} else {
			msg = strings.TrimSpace(msg + "\n\n" + notice)
			failure.Message = strings.TrimSpace(failure.Message + "\n\n" + notice)
		}
	}
	report := kept.applyStorageLocations(kept.changes.report(nil, kept.checkpointID != ""))
	criteriaJSON := q.evaluateRoundCriteria(ctx, task, kept.changes, false, "", report)
	var won bool
	var next settlementOutcome
	err = q.Branches.retryOnFullDisk(func() (err error) {
		won, next, err = q.store.FailJob(ctx, claimed, msg, failure, kept, criteriaJSON)
		return err
	})
	if err != nil {
		return false, err
	}
	if !won {
		return false, nil
	}
	if !missing && kept.checkpointID == "" && kept.unsaved != nil && !kept.held && !kept.inRecoveryFolder && task.WorkspaceRoot != "" {
		if err := q.Branches.settleFailedMountedRuntime(ctx, task); err != nil {
			workerWorkspaceLog.Warn("failed to settle mounted runtime after failure", "job_id", task.ID, "error", err)
		}
	}
	if !kept.any() {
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
	q.notifyHeldByPause(ctx, claimed.ID)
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
		for _, job := range ready {
			q.notifyHeldByPause(ctx, job.WorkerJobID)
		}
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


func (q *SQLQueue) evaluateRoundCriteria(
	ctx context.Context,
	task *api.WorkerTask,
	changes RoundChanges,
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

	projectDir := strings.TrimSpace(task.WorkspacePath)
	if projectDir == "" {
		if refs := q.Branches.rootRefs(ctx, task); len(refs) > 0 {
			projectDir = strings.TrimSpace(refs[0].Path)
		}
	}
	return eval(ctx, task, projectDir, jobComplete, summary, changes, report)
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

// MarkOutcomeDelivered records the current outcome for a fixture.
func (q *SQLQueue) MarkOutcomeDelivered(ctx context.Context, jobID string) error {
	pending, ok, err := q.reads.GetPendingOutcome(ctx, jobID)
	if err != nil || !ok {
		return err
	}
	_, err = q.MarkOutcomeDeliveredFor(ctx, jobID, pending.Kind, pending.ID)
	return err
}

// MarkOutcomeDeliveredFor acknowledges one specific outcome row if it is still
// the undelivered outcome for jobID. Zero rows affected returns (false, nil).
func (q *SQLQueue) MarkOutcomeDeliveredFor(ctx context.Context, jobID string, kind OutcomeKind, outcomeID string) (bool, error) {
	now := sql.NullString{String: timelayout.Format(time.Now().UTC()), Valid: true}
	var n int64
	var err error
	switch kind {
	case OutcomeKindResult:
		n, err = q.store.queries.MarkWorkerResultDelivered(ctx, db.MarkWorkerResultDeliveredParams{
			WorkerJobID: jobID,
			OutcomeID:   outcomeID,
			DeliveredAt: now,
		})
	case OutcomeKindDecision:
		n, err = q.store.queries.MarkWorkerDecisionDelivered(ctx, db.MarkWorkerDecisionDeliveredParams{
			WorkerJobID: jobID,
			OutcomeID:   outcomeID,
			DeliveredAt: now,
		})
	default:
		return false, fmt.Errorf("mark outcome delivered for %s: unknown outcome kind %q", jobID, kind)
	}
	if err == nil && n > 0 {
		q.NotifyRunnable()
	}
	return n > 0, err
}
