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
)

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
	pending, err := store.PendingAgentResumes(ctx)
	if err != nil {
		return err
	}
	var watchErr error
	if watchStore := loop.WatchStore(); watchStore != nil {
		watchErr = watchStore.Recover(ctx)
		if _, fault := bootrecovery.SplitItems(watchErr); fault != nil {
			return watchErr
		}
	}
	leases, err := store.Active(ctx)
	if err != nil {
		return errors.Join(watchErr, err)
	}
	for _, lease := range leases {
		// A stopped chat keeps its wait only while the stop could not be settled.
		stopped, err := loop.WatchStore().IsSessionStopped(ctx, lease.SessionID)
		if err != nil {
			return errors.Join(watchErr, err)
		}
		if stopped {
			continue
		}
		if program, parked := lease.Program(); parked {
			loop.recoverParkedProgram(ctx, lease, program)
			continue
		}
		triggers := []WaitTrigger{WaitTriggerTimer}
		for _, condition := range lease.Conditions {
			triggers = append(triggers, WaitTrigger(condition.Kind))
		}
		handles := conditionTargets(lease.Conditions, WaitTriggerProcessDone).filter()
		until := lease.Deadline
		if strings.TrimSpace(lease.WorkerJobID) != "" {
			triggers = removeWaitTrigger(triggers, WaitTriggerTimer)
		} else if until.IsZero() {
			until = time.Now().UTC().Add(loop.Facts.capSleepDuration(ctx, lease.SessionID, MaxWaitSeconds*time.Second))
		}
		outcome, recErr := reconcileRecoveredWholeSetLease(ctx, loop, store, lease, triggers)
		if outcome == recoveredWholeSetSettled {
			continue
		}
		if hasUnscopedProcessCondition(lease.Conditions) && !loop.processCycleOpen(lease.SessionID, nil) {
			loop.recoverProcessWait(ctx, lease)
			continue
		}
		loop.Waits.enterSleep(ctx, lease.SessionID, sleepArm{
			until: until, untilComplete: lease.UntilComplete, reason: lease.Reason,
			triggers: triggers, conditions: lease.Conditions,
			processHandles: handles, workerHandles: conditionTargets(lease.Conditions, WaitTriggerNextWorkerDone).filter(),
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
			slog.WarnContext(ctx, "the workers of a recovered wait could not be read; asked again with the next pass",
				"component", loopLogComponent, "session_id", lease.SessionID, "lease_id", lease.ID, "error", recErr)
			loop.Nudges.hold(lease.SessionID, &pendingLoopWake{wake: anchor.LoopWake, recoveredWait: &lease, dedupKey: wakeDedupKey{owner: lease.SessionID, leaseID: lease.ID}}, true)
		}
	}
	for _, lease := range pending {
		loop.Deliveries.rememberWaitWinner(ctx, lease.SessionID, lease.ProjectID, lease.ID, lease.Winner)
		_ = loop.Nudges.Nudge(ctx, lease.SessionID, anchor.LoopWake, anchor.LoopWake, lease.ID, anchor.Envelope{})
	}
	return watchErr
}
