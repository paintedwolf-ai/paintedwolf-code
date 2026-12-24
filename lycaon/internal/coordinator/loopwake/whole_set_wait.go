package loopwake

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

const (
	allWorkersIdleSatisfiedReport       = "No working or asking rounds remain."
	workerDecisionNeededKind            = "worker_decision_needed"
	workerDecisionPendingReport         = "A worker decision is pending."
	prerequisiteActionRequiredReport    = "A dependent worker is held on a failed or rejected prerequisite."
	workerStateUnknownCode              = "WORKER_STATE_UNKNOWN"
	workerStateUnknownRecoveryReport    = "Worker state remained unavailable after bounded recovery rechecks."
	maxGenerationCommitAttempts         = 4
	recoveredWholeSetRecheckMaxAttempts = 5
	recoveredWholeSetRecheckBaseDelay   = 50 * time.Millisecond
	recoveredWholeSetRecheckMaxDelay    = 2 * time.Second
)

type recoveredWholeSetOutcome uint8

const (
	recoveredWholeSetUnchanged recoveredWholeSetOutcome = iota
	recoveredWholeSetSettled
	recoveredWholeSetNeedsRecheck
)

func workerRoundHandles(keys []workeroutcomes.WorkerRoundKey) []string {
	if len(keys) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(keys))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		h := strings.TrimSpace(k.WorkerName)
		if h == "" {
			h = strings.TrimSpace(k.JobID)
		}
		if h == "" {
			h = strings.TrimSpace(k.WorkerID)
		}
		if h == "" {
			continue
		}
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	return out
}

func wholeSetInterruptCondition(proj workeroutcomes.WholeSetProjection) (awaitstore.Condition, bool) {
	switch proj.InterruptReason {
	case workeroutcomes.WaitInterruptDecision:
		return awaitstore.Condition{
			Kind:    workerDecisionNeededKind,
			Outcome: awaitstore.Outcome(workeroutcomes.WaitInterruptDecision),
			Handles: workerRoundHandles(proj.AskingWorkers),
			Report:  workerDecisionPendingReport,
		}, true
	case workeroutcomes.WaitInterruptPrerequisiteAction:
		return awaitstore.Condition{
			Kind:    string(workeroutcomes.WaitInterruptPrerequisiteAction),
			Outcome: awaitstore.Outcome(workeroutcomes.WaitInterruptPrerequisiteAction),
			Handles: workerRoundHandles(proj.ActionableDependents),
			Report:  prerequisiteActionRequiredReport,
		}, true
	default:
		return awaitstore.Condition{}, false
	}
}

func conditionDependsOnWorkerGeneration(cond awaitstore.Condition) bool {
	switch cond.Kind {
	case string(WaitTriggerAllWorkersIdle), workerDecisionNeededKind, string(workeroutcomes.WaitInterruptPrerequisiteAction):
		return true
	default:
		return false
	}
}

func wholeSetDirectOutcome(
	ctx context.Context,
	loop *WaitSubscriptions,
	sessionID string,
	triggers []WaitTrigger,
	explicitConditions bool,
) (*awaitstore.Condition, *awaitstore.ParentGenerationGuard, error) {
	batchPhase := loop.Policy.coordinatorBatchState(ctx, sessionID).Phase
	batchClosed := batchPhase == batch.PhaseClosed
	soloDurationWait := !explicitConditions && batchPhase == batch.PhasePreDispatch
	pendingUserInput := loop.Facts.sessionHasPendingUserInput(ctx, sessionID)

	subscribesNext := !batchClosed && !pendingUserInput && batchPhase != batch.PhasePreDispatch && waitSubscribesNextWorkerDone(triggers)
	subscribesAll := !batchClosed && !soloDurationWait && !pendingUserInput && waitSubscribesAllWorkersIdle(triggers)
	if !subscribesNext && !subscribesAll {
		return nil, nil, nil
	}

	proj, hasGen, readErr := loop.Cycles.WholeSetWait(ctx, sessionID, "")
	if readErr != nil || !proj.Known {
		return nil, nil, unknownReadError(readErr, proj.Unknown, sessionID, "worker state unknown during wait admission")
	}
	var guard *awaitstore.ParentGenerationGuard
	if hasGen {
		guard = &awaitstore.ParentGenerationGuard{
			ParentSessionID: sessionID,
			Expected:        proj.Generation,
		}
	}
	if cond, interrupted := wholeSetInterruptCondition(proj); interrupted {
		return &cond, guard, nil
	}
	if subscribesNext && proj.Satisfied {
		return &awaitstore.Condition{
			Kind:    string(WaitTriggerNextWorkerDone),
			Outcome: "satisfied",
			Report:  "The dispatched workers have finished.",
		}, guard, nil
	}
	if subscribesAll && proj.Satisfied {
		return &awaitstore.Condition{
			Kind:    string(WaitTriggerAllWorkersIdle),
			Outcome: "satisfied",
			Report:  allWorkersIdleSatisfiedReport,
		}, guard, nil
	}
	return nil, guard, nil
}

func waitImmediateCondition(winner awaitstore.Condition, triggerNames []string) (string, error) {
	if winner.Kind == string(WaitTriggerAllWorkersIdle) || winner.Kind == string(WaitTriggerNextWorkerDone) {
		return waitAlreadySatisfied(winner.Kind, winner.Report, triggerNames)
	}
	out, err := literaljson.Marshal(WaitToolResult{
		Status:     winner.Kind,
		Reason:     winner.Report,
		Conditions: []awaitstore.Condition{winner},
	})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func generationMismatchReadUnknown(sessionID, detail string) *workeroutcomes.ReadUnknownError {
	return &workeroutcomes.ReadUnknownError{
		Kind:      workeroutcomes.ReadUnknownReadFailed,
		SessionID: sessionID,
		Detail:    detail,
		Err:       workeroutcomes.ErrTornWorkerRead,
	}
}

func recoveryLeaseInactive(ctx context.Context, loop *WaitSubscriptions, lease awaitstore.Lease) bool {
	return ctx.Err() != nil || waitDeadlineExpired(loop, lease)
}

func reconcileRecoveredWholeSetLease(
	ctx context.Context,
	loop *WaitSubscriptions,
	store *awaitstore.Store,
	lease awaitstore.Lease,
	triggers []WaitTrigger,
) (recoveredWholeSetOutcome, error) {
	if strings.TrimSpace(lease.WorkerJobID) != "" || !waitSubscribesAllWorkersIdle(triggers) {
		return recoveredWholeSetUnchanged, nil
	}
	if recoveryLeaseInactive(ctx, loop, lease) {
		return recoveredWholeSetUnchanged, nil
	}
	for attempt := range maxGenerationCommitAttempts {
		if recoveryLeaseInactive(ctx, loop, lease) {
			return recoveredWholeSetUnchanged, nil
		}
		proj, hasGen, readErr := loop.Cycles.WholeSetWait(ctx, lease.SessionID, "")
		if recoveryLeaseInactive(ctx, loop, lease) {
			return recoveredWholeSetUnchanged, nil
		}
		if readErr != nil || !proj.Known {
			unk := unknownReadError(readErr, proj.Unknown, lease.SessionID, "worker state unknown during wait recovery")
			return recoveredWholeSetNeedsRecheck, unk
		}
		var winner awaitstore.Condition
		if cond, interrupted := wholeSetInterruptCondition(proj); interrupted {
			winner = cond
		} else if proj.Satisfied {
			winner = awaitstore.Condition{
				Kind:    string(WaitTriggerAllWorkersIdle),
				Outcome: "satisfied",
				Report:  allWorkersIdleSatisfiedReport,
			}
		} else {
			return recoveredWholeSetUnchanged, nil
		}
		if recoveryLeaseInactive(ctx, loop, lease) {
			return recoveredWholeSetUnchanged, nil
		}
		var won bool
		var settleErr error
		if hasGen {
			won, settleErr = store.SettleLeaseIfGeneration(ctx, lease.ID, "resolved", winner, awaitstore.ParentGenerationGuard{
				ParentSessionID: lease.SessionID,
				Expected:        proj.Generation,
			})
		} else {
			won, settleErr = store.SettleLease(ctx, lease.ID, "resolved", winner)
		}
		if errors.Is(settleErr, awaitstore.ErrGenerationMismatch) {
			if attempt+1 == maxGenerationCommitAttempts {
				return recoveredWholeSetNeedsRecheck, generationMismatchReadUnknown(
					lease.SessionID,
					"parent worker generation changed during wait recovery",
				)
			}
			continue
		}
		if settleErr != nil {
			return recoveredWholeSetNeedsRecheck, settleErr
		}
		if won {
			loop.resumeResolvedLease(ctx, lease, winner)
		}
		// Whether this call won or another winner already settled the lease,
		// do not reinstall sleep over a settled lease.
		return recoveredWholeSetSettled, nil
	}
	return recoveredWholeSetNeedsRecheck, generationMismatchReadUnknown(
		lease.SessionID,
		"parent worker generation changed during wait recovery",
	)
}

func startRecoveredWholeSetRecheck(
	ctx context.Context,
	loop *WaitSubscriptions,
	store *awaitstore.Store,
	lease awaitstore.Lease,
	triggers []WaitTrigger,
	initialErr error,
) {
	if loop == nil || store == nil || loop.Waits == nil {
		return
	}
	recheckCtx, finishWork, err := loop.Waits.timerWork.Begin(ctx)
	if err != nil {
		return
	}
	slog.WarnContext(recheckCtx, "recovered whole-set wait read unknown; scheduling bounded rechecks",
		"component", "coordinator_loop", "session_id", lease.SessionID, "lease_id", lease.ID, "error", initialErr)
	go func() {
		defer finishWork()
		defer observability.GuardPanic("coordinator.loopwake.recovered_whole_set_recheck")
		runRecoveredWholeSetRecheck(recheckCtx, loop, store, lease, triggers, initialErr)
	}()
}

func runRecoveredWholeSetRecheck(
	ctx context.Context,
	loop *WaitSubscriptions,
	store *awaitstore.Store,
	lease awaitstore.Lease,
	triggers []WaitTrigger,
	lastErr error,
) {
	delay := loop.recoveredRecheckBaseDelay
	if delay <= 0 {
		delay = recoveredWholeSetRecheckBaseDelay
	}
	for range recoveredWholeSetRecheckMaxAttempts {
		timerFired := make(chan struct{})
		stopTimer := loop.clock().AfterFunc(delay, func() { close(timerFired) })
		select {
		case <-ctx.Done():
			stopTimer()
			return
		case <-timerFired:
		}
		if ctx.Err() != nil {
			return
		}
		if delay < recoveredWholeSetRecheckMaxDelay {
			delay *= 2
			if delay > recoveredWholeSetRecheckMaxDelay {
				delay = recoveredWholeSetRecheckMaxDelay
			}
		}

		finish, open := loop.Nudges.lifetimes.enter(lease.SessionID)
		if !open {
			return
		}
		done, nextErr := stepRecoveredWholeSetRecheck(ctx, loop, store, lease, triggers)
		finish()
		if done || ctx.Err() != nil {
			return
		}
		if nextErr != nil {
			lastErr = nextErr
		}
	}

	if ctx.Err() != nil || waitDeadlineExpired(loop, lease) {
		return
	}
	// Exhausted bounded rechecks: surface persistent unknown failure cleanly
	// without fabricating all_workers_idle satisfaction or launching a model.
	finish, open := loop.Nudges.lifetimes.enter(lease.SessionID)
	if !open {
		return
	}
	defer finish()
	if ctx.Err() != nil || waitDeadlineExpired(loop, lease) {
		return
	}
	winner := awaitstore.Condition{
		Kind:    string(WaitTriggerAllWorkersIdle),
		Outcome: awaitstore.Outcome(workeroutcomes.WaitInterruptUnknown),
		Code:    workerStateUnknownCode,
		Report:  workerStateUnknownRecoveryReport,
	}
	active, ok, lookupErr := store.ForSession(ctx, lease.SessionID)
	if ctx.Err() != nil || waitDeadlineExpired(loop, lease) {
		return
	}
	if lookupErr != nil {
		// Lease store is unreadable: surface recoverable host failure without
		// launching a model and leave durable recovery intact.
		_ = loop.Deliveries.surfaceRecoveredWaitFailure(ctx, RecoveredWaitFailure{
			SessionID: lease.SessionID,
			ProjectID: lease.ProjectID,
			LeaseID:   lease.ID,
			Condition: winner,
			Err:       lookupErr,
			Armed:     true,
		})
		return
	}
	if !ok || active.ID != lease.ID {
		return
	}
	won, settleErr := store.SettleLease(ctx, lease.ID, "resolved", winner)
	if settleErr != nil {
		// Lease store is unwritable: surface recoverable host failure without
		// launching a model and leave durable recovery intact.
		_ = loop.Deliveries.surfaceRecoveredWaitFailure(ctx, RecoveredWaitFailure{
			SessionID: lease.SessionID,
			ProjectID: lease.ProjectID,
			LeaseID:   lease.ID,
			Condition: winner,
			Err:       settleErr,
			Armed:     true,
		})
		return
	}
	if !won {
		return
	}
	// Route through WaitDeliveries so both live exhaustion and restart replay
	// of a settled unknown winner share one non-model host failure path.
	loop.settleRefreshLease(lease)
	activity := loop.Waits.beginWaitDelivery(ctx, lease.SessionID, lease.ToolCallID)
	delivery := loop.Deliveries.rememberWaitDelivery(ctx, lease.SessionID, lease.ProjectID, lease.ID, winner, activity)
	loop.Waits.breakSleep(ctx, lease.SessionID, winner.Kind, false)
	if delivery != nil {
		if loop.Deliveries.sameWaitWinner(lease.SessionID, delivery) && delivery.deliveryActive.CompareAndSwap(false, true) {
			defer delivery.deliveryActive.Store(false)
			if loop.Deliveries.sameWaitWinner(lease.SessionID, delivery) {
				loop.Deliveries.deliverUnknownWaitFailure(ctx, lease.SessionID, delivery)
			}
		}
		return
	}
	_ = loop.Deliveries.surfaceRecoveredWaitFailure(ctx, RecoveredWaitFailure{
		SessionID: lease.SessionID,
		ProjectID: lease.ProjectID,
		LeaseID:   lease.ID,
		Condition: winner,
		Err:       lastErr,
	})
}

func stepRecoveredWholeSetRecheck(
	ctx context.Context,
	loop *WaitSubscriptions,
	store *awaitstore.Store,
	lease awaitstore.Lease,
	triggers []WaitTrigger,
) (done bool, err error) {
	if recoveryLeaseInactive(ctx, loop, lease) {
		return true, nil
	}
	active, ok, lookupErr := store.ForSession(ctx, lease.SessionID)
	if recoveryLeaseInactive(ctx, loop, lease) {
		return true, nil
	}
	if lookupErr != nil {
		return false, lookupErr
	}
	if !ok || active.ID != lease.ID {
		return true, nil
	}
	outcome, recErr := reconcileRecoveredWholeSetLease(ctx, loop, store, lease, triggers)
	switch outcome {
	case recoveredWholeSetSettled:
		return true, nil
	case recoveredWholeSetUnchanged:
		return recErr == nil, recErr
	default:
		return false, recErr
	}
}
