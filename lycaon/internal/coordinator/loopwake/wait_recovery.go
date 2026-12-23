package loopwake

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/tools"
)

func restoreWaitRequest(ctx context.Context, loop *WaitSubscriptions, store *awaitstore.Store, tctx tools.ToolContext, request *waitRequest) error {
	if strings.TrimSpace(tctx.Identity.WorkerJobID) == "" {
		if subscription, complete := loop.Waits.runtimeWaitSubscription(tctx.Identity.SessionID); complete {
			if !request.ExplicitConditions {
				request.Conditions = subscription.Conditions
				request.Triggers = subscription.Triggers
				request.ProcessHandles = subscription.ProcessHandles
				request.WorkerHandles = subscription.WorkerHandles
				request.WatchHandles = watchHandlesFromConditions(subscription.Conditions)
			}
			if !request.ExplicitMode {
				request.UntilComplete = subscription.UntilComplete
				if subscription.UntilComplete {
					request.TimeoutMS = MaxWaitSeconds * 1000
				}
			}
			return nil
		}
	}
	if store == nil {
		return nil
	}
	lease, found, err := store.LatestResumeCandidateForOwner(ctx, tctx.Identity.SessionID, tctx.Identity.WorkerJobID)
	if err != nil || !found {
		return err
	}
	if !request.ExplicitMode {
		request.UntilComplete = lease.UntilComplete
		request.ResumeDeadline = lease.Deadline
		if lease.UntilComplete {
			request.TimeoutMS = MaxWaitSeconds * 1000
		}
	}
	if !request.ExplicitConditions {
		request.Conditions = append([]awaitstore.Condition(nil), lease.Conditions...)
		request.Triggers, request.ProcessHandles = triggersFromConditions(request.Conditions)
		request.WorkerHandles = workerHandlesFromConditions(request.Conditions)
		request.WatchHandles = watchHandlesFromConditions(request.Conditions)
	}
	return nil
}

// RecoverWaitLeases reconstructs timers, subscriptions and active probes after
// boot. A parked program did not survive the restart, so its lease resolves
// with the program's partial result. Worker deadlines and runnable transitions
// remain owned by the worker queue transaction.
func RecoverWaitLeases(ctx context.Context, loop *WaitSubscriptions, store *awaitstore.Store) error {
	if loop == nil || store == nil {
		return nil
	}
	// Watch recovery, timers and lost programs deliver their own settlements.
	// Replay only results that were already pending when recovery began.
	pending, pendingErr := store.PendingAgentResumes(ctx)
	if _, fault := bootrecovery.SplitItems(pendingErr); fault != nil {
		return fault
	}
	var watchErr error
	if watchStore := loop.WatchStore(); watchStore != nil {
		watchErr = watchStore.Recover(ctx)
		if _, fault := bootrecovery.SplitItems(watchErr); fault != nil {
			return errors.Join(pendingErr, watchErr)
		}
	}
	leases, leaseErr := store.Active(ctx)
	if _, fault := bootrecovery.SplitItems(leaseErr); fault != nil {
		return errors.Join(pendingErr, watchErr, leaseErr)
	}
	rearmErr := bootrecovery.Each(ctx, "wait", leases, func(lease awaitstore.Lease) string { return lease.ID },
		func(ctx context.Context, lease awaitstore.Lease) error { return loop.recoverLease(ctx, store, lease) })
	settled := errors.Join(pendingErr, watchErr, leaseErr, rearmErr)
	if _, fault := bootrecovery.SplitItems(settled); fault != nil {
		return settled
	}
	for _, lease := range pending {
		loop.Deliveries.rememberWaitWinner(ctx, lease.SessionID, lease.ProjectID, lease.ID, lease.Winner)
		_ = loop.Nudges.Nudge(ctx, lease.SessionID, anchor.LoopWake, anchor.LoopWake, lease.ID, anchor.Envelope{})
	}
	return errors.Join(settled, recoverOwedWorkerWakesForStore(ctx, loop, store))
}

// recoverLease arms one wait again, or settles it when its result is already known.
func (loop *WaitSubscriptions) recoverLease(ctx context.Context, store *awaitstore.Store, lease awaitstore.Lease) error {
	if programID, parked := leaseProgram(lease); parked {
		return loop.recoverParkedProgram(ctx, store, lease, programID)
	}
	triggers := []WaitTrigger{WaitTriggerTimer}
	var handles []string
	for _, condition := range lease.Conditions {
		triggers = append(triggers, WaitTrigger(condition.Kind))
		if condition.Kind == string(WaitTriggerProcessDone) {
			handles = append(handles, condition.Handles...)
		}
	}
	until := lease.Deadline
	if strings.TrimSpace(lease.WorkerJobID) != "" {
		triggers = removeWaitTrigger(triggers, WaitTriggerTimer)
	} else if until.IsZero() {
		until = time.Now().UTC().Add(loop.Facts.capSleepDuration(ctx, lease.SessionID, MaxWaitSeconds*time.Second))
	}
	outcome, recErr := reconcileRecoveredWholeSetLease(ctx, loop, store, lease, triggers)
	if outcome == recoveredWholeSetSettled {
		return nil
	}
	if outcome == recoveredWholeSetUnchanged && recErr != nil {
		return recErr
	}
	loop.Waits.enterSleep(ctx, lease.SessionID, sleepArm{
		until: until, untilComplete: lease.UntilComplete, reason: lease.Reason,
		triggers: triggers, processHandles: handles, workerHandles: workerHandlesFromConditions(lease.Conditions),
		watchHandles:   watchHandlesFromConditions(lease.Conditions),
		refusalHandles: loop.watchedCommands(ctx, lease.SessionID, watchHandlesFromConditions(lease.Conditions)),
		mover:          SleepMoverHost,
		caller:         waitCaller{tool: "wait", toolCallID: lease.ToolCallID},
		holdKind:       SleepHoldExplicitWait,
		trigger:        "wait_recovery",
		leaseID:        lease.ID,
	})
	startConditionMonitor(ctx, loop, store, lease)
	if outcome == recoveredWholeSetNeedsRecheck {
		startRecoveredWholeSetRecheck(ctx, loop, store, lease, triggers, recErr)
	}
	return nil
}

func recoverOwedWorkerWakesForStore(ctx context.Context, loop *WaitSubscriptions, store *awaitstore.Store) error {
	if loop == nil || store == nil {
		return nil
	}
	parents, err := store.ParentSessionsWithWorkerState(ctx)
	if err != nil {
		return err
	}
	for _, sessionID := range parents {
		if err := recoverOwedWorkerWakesForSession(ctx, loop, store, sessionID); err != nil {
			slog.WarnContext(ctx, "owed worker wake recovery deferred for bounded retry",
				"component", loopLogComponent, "session_id", sessionID, "error", err)
			if loop.Nudges != nil {
				loop.Nudges.deferForReadRetry(ctx, sessionID, pendingLoopWake{
					wake:               anchor.LoopWake,
					inform:             anchor.LoopWake,
					recoverOwedOnRetry: true,
				}, err)
			}
		}
	}
	return nil
}

func recoverOwedWorkerWakesForSession(ctx context.Context, loop *WaitSubscriptions, store *awaitstore.Store, sessionID string) error {
	if store != nil {
		lease, active, err := store.ForSession(ctx, sessionID)
		if err != nil {
			return err
		}
		if active && strings.TrimSpace(lease.WorkerJobID) == "" {
			return nil
		}
	}
	return recoverOwedWorkerWakes(ctx, loop, sessionID)
}

// recoverOwedWorkerWakes inspects durable parent worker facts for sessionID
// after a restart (including a crash after outcome commit before wake enqueue)
// and re-enqueues deduplicated wakes for still-owed completions while
// preserving genuine holds, explicit stops, superseded batches, and active
// durable leases.
func recoverOwedWorkerWakes(ctx context.Context, loop *WaitSubscriptions, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if loop == nil || sessionID == "" {
		return nil
	}
	if loop.Waits.isExplicitlyStopped(sessionID) {
		return nil
	}
	if loop.Nudges != nil && loop.Nudges.Turns != nil {
		blocked, err := loop.Nudges.Turns.hostTurnBlockedStatus(ctx, sessionID)
		if err != nil {
			return err
		}
		if blocked {
			return nil
		}
	}
	if loop.Policy != nil {
		liveBatch, err := loop.Policy.coordinatorBatchStateStrict(ctx, sessionID)
		if err != nil {
			return err
		}
		if liveBatch.Phase == batch.PhaseClosed {
			return nil
		}
	}
	reading, _, err := loop.Cycles.ReadParent(ctx, sessionID)
	if err != nil || !reading.Known {
		return unknownReadError(err, reading.Unknown, sessionID, "worker state unknown during restart recovery")
	}
	ob := reading.Obligations()
	jobIDs := make([]string, 0, len(ob.AskingJobIDs)+len(ob.PendingDeliveryJobs)+len(ob.UnaccountedJobIDs)+len(ob.PendingOverlayJobIDs)+len(ob.ActionableDependentJobIDs))
	seen := make(map[string]struct{})
	appendUnique := func(ids []string) {
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			jobIDs = append(jobIDs, id)
		}
	}
	appendUnique(ob.AskingJobIDs)
	appendUnique(ob.PendingDeliveryJobs)
	appendUnique(ob.UnaccountedJobIDs)
	appendUnique(ob.PendingOverlayJobIDs)
	appendUnique(ob.ActionableDependentJobIDs)
	for _, jobID := range jobIDs {
		observation, err := loop.observeCompletion(ctx, sessionID, jobID)
		if err != nil {
			return err
		}
		if !observation.Owed {
			continue
		}
		env := anchor.Envelope{WorkerAttempt: observation.Attempt}
		_ = loop.Nudges.NudgeAfterWorkerJobTerminal(
			ctx,
			sessionID,
			jobID,
			anchor.WorkerTaskFinished,
			anchor.WorkerTaskFinished,
			"",
			env,
		)
	}
	return nil
}
