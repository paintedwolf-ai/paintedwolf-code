package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
	// The mount goes after the failure is recorded, and what it held moves then. The notice is stored
	// before that, so it must stay true if the move fails or the engine stops.
	settles := !missing && kept.checkpointID == "" && kept.unsaved != nil && !kept.held && kept.recoveryFolder == "" && task.WorkspaceRoot != ""
	folder, moves := task.WorkspaceRoot, false
	if settles {
		if to, mounted := q.Branches.mountedRecoveryFolder(task); mounted {
			folder, moves = to, true
		}
	}
	kept.describe(q.failureCatalog, folder, moves)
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
	if settles {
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
// Each worker settles in a transaction of its own: wait, transition, and event
// together. A job that cannot be read is left out until repaired; a database
// error ends the pass. Commands are stopped and workers told only for what was
// committed.
func (q *SQLQueue) ResumeReadyWaits(ctx context.Context) (int, error) {
	q.mu.Lock()
	loop := q.waitLoop
	q.mu.Unlock()
	if loop != nil {
		loop.AskAgain(ctx)
	}
	now := timelayout.Format(time.Now().UTC())
	var (
		resumed     []string
		stop        []string
		resumedJobs []string
	)
	notify := func() {
		if len(resumed) > 0 {
			if q.store.outbox != nil {
				q.store.outbox.Notify()
			}
			q.NotifyRunnable()
		}
		if loop != nil {
			if len(stop) > 0 {
				loop.StopCommands(ctx, stop)
			}
			if len(resumed) > 0 {
				loop.Resumed(ctx, resumed)
			}
		}
		// A paused run holds a job the moment it is runnable again.
		for _, jobID := range resumedJobs {
			q.notifyHeldByPause(ctx, jobID)
		}
	}

	parked, err := q.store.queries.ListParkedWorkerWaits(ctx)
	if err != nil {
		return 0, err
	}
	for _, wait := range parked {
		if wait.DeadlineAt.Valid && wait.DeadlineAt.String != "" && wait.DeadlineAt.String <= now {
			won, err := q.settleAndResumeWait(ctx, wait.WorkerJobID, wait.ID, "timed_out", awaitstore.Condition{Kind: "timer"})
			if err != nil {
				if db.IsDamaged(err) {
					q.damaged.LeaveOut(ctx, wait.WorkerJobID, "a waiting worker job cannot be read and is left out until it is repaired",
						"job_id", wait.WorkerJobID, "error", err)
					continue
				}
				notify()
				return len(resumed), err
			}
			if won {
				q.damaged.Read(wait.WorkerJobID)
				resumed = append(resumed, wait.SessionID)
				resumedJobs = append(resumedJobs, wait.WorkerJobID)
			}
			continue
		}
		unread, err := q.store.queries.HasUnreadRoundInstruction(ctx, wait.WorkerJobID)
		if err != nil {
			notify()
			return len(resumed), err
		}
		if unread == 0 {
			continue
		}
		lease := awaitstore.Lease{ID: wait.ID}
		if err := json.Unmarshal([]byte(wait.ConditionsJson), &lease.Conditions); err != nil {
			q.damaged.LeaveOut(ctx, wait.ID, "a parked wait's conditions cannot be read and is left out until it is repaired",
				"lease_id", wait.ID, "job_id", wait.WorkerJobID, "error", err)
			continue
		}
		q.damaged.Read(wait.ID)
		if _, command := lease.Program(); command {
			stop = append(stop, wait.SessionID)
			continue
		}
		won, err := q.settleAndResumeWait(ctx, wait.WorkerJobID, wait.ID, "resolved", awaitstore.Condition{Kind: "instruction", Outcome: "received"})
		if err != nil {
			if db.IsDamaged(err) {
				q.damaged.LeaveOut(ctx, wait.WorkerJobID, "a waiting worker job cannot be read and is left out until it is repaired",
					"job_id", wait.WorkerJobID, "error", err)
				continue
			}
			notify()
			return len(resumed), err
		}
		if won {
			q.damaged.Read(wait.WorkerJobID)
			resumed = append(resumed, wait.SessionID)
			resumedJobs = append(resumedJobs, wait.WorkerJobID)
		}
	}

	ready, err := q.store.queries.ListReadyWaitingWorkerJobs(ctx)
	if err != nil {
		notify()
		return len(resumed), err
	}
	for _, job := range ready {
		if slices.Contains(resumedJobs, job.WorkerJobID) {
			continue
		}
		won, err := q.settleAndResumeWait(ctx, job.WorkerJobID, "", "", awaitstore.Condition{})
		if err != nil {
			if db.IsDamaged(err) {
				q.damaged.LeaveOut(ctx, job.WorkerJobID, "a waiting worker job cannot be read and is left out until it is repaired",
					"job_id", job.WorkerJobID, "error", err)
				continue
			}
			notify()
			return len(resumed), err
		}
		if won {
			q.damaged.Read(job.WorkerJobID)
			resumed = append(resumed, job.SessionID)
			resumedJobs = append(resumedJobs, job.WorkerJobID)
		}
	}
	notify()
	return len(resumed), nil
}

// settleAndResumeWait settles one worker's wait (when leaseID is non-empty),
// moves the job back to pending, and stages its job event in one transaction.
func (q *SQLQueue) settleAndResumeWait(ctx context.Context, jobID, leaseID, leaseStatus string, winner awaitstore.Condition) (bool, error) {
	tx, err := q.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if leaseID != "" {
		won, err := awaitstore.SettleLeaseIn(ctx, tx, leaseID, leaseStatus, winner)
		if err != nil {
			return false, err
		}
		if !won {
			return false, nil
		}
	}
	changed, err := q.store.queries.WithTx(tx).ResumeWaitingWorkerJob(ctx, jobID)
	if err != nil {
		return false, err
	}
	if changed == 1 {
		if err := q.store.jobs.EnqueueJobEventTx(ctx, tx, q.store.outbox, jobID); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return changed == 1, nil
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
