package loopwake

import (
	"context"
	"errors"
	"strings"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

const (
	workerDecisionNeededKind = "worker_decision_needed"

	workerStateUnknownCode = "WORKER_STATE_UNKNOWN"

	maxGenerationCommitAttempts = 4
)

type recoveredWholeSetOutcome uint8

const (
	recoveredWholeSetUnchanged recoveredWholeSetOutcome = iota
	recoveredWholeSetSettled
	recoveredWholeSetNeedsRecheck
)

// wholeSetCondition is shared by immediate, live and recovered waits.
func wholeSetCondition(proj workeroutcomes.WholeSetProjection, reports workeroutcomes.WaitReports, trigger WaitTrigger) (awaitstore.Condition, bool) {
	kind := string(proj.InterruptReason)
	var report string
	switch proj.InterruptReason {
	case workeroutcomes.WaitInterruptUnknown:
		return awaitstore.Condition{}, false
	case workeroutcomes.WaitInterruptNone:
		if !proj.Satisfied {
			return awaitstore.Condition{}, false
		}
		report = reports.AllIdle
		if trigger == WaitTriggerNextWorkerDone {
			report = reports.DispatchedFinished
		}
		return awaitstore.Condition{Kind: string(trigger), Outcome: awaitstore.OutcomeSatisfied, Report: report}, true
	case workeroutcomes.WaitInterruptDecision:
		kind = workerDecisionNeededKind
		report = reports.DecisionPending
	case workeroutcomes.WaitInterruptInstructions:
		report = reports.InstructionsUnreadable
	case workeroutcomes.WaitInterruptPrerequisiteAction:
		report = reports.PrerequisiteAction
	}
	if !proj.InterruptReason.Interrupts() {
		return awaitstore.Condition{}, false
	}
	return awaitstore.Condition{Kind: kind, Outcome: awaitstore.Outcome(proj.InterruptReason), Handles: proj.InterruptHandles(), Report: report}, true
}

func conditionDependsOnWorkerGeneration(cond awaitstore.Condition) bool {
	return cond.Kind == string(WaitTriggerAllWorkersIdle) || cond.Kind == workerDecisionNeededKind || workeroutcomes.WaitInterruptReason(cond.Kind).Interrupts()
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
	trigger := WaitTriggerAllWorkersIdle
	if subscribesNext {
		trigger = WaitTriggerNextWorkerDone
	}
	if cond, ok := wholeSetCondition(proj, loop.waitReports, trigger); ok {
		return &cond, guard, nil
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
		winner, ok := wholeSetCondition(proj, loop.waitReports, WaitTriggerAllWorkersIdle)
		if !ok {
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

// stepRecoveredWholeSetRecheck returns nil once the wait needs no further look:
// it is over, or its workers are still at work and their own events end it.
func stepRecoveredWholeSetRecheck(
	ctx context.Context,
	loop *WaitSubscriptions,
	store *awaitstore.Store,
	lease awaitstore.Lease,
	triggers []WaitTrigger,
) error {
	if recoveryLeaseInactive(ctx, loop, lease) {
		return nil
	}
	active, ok, err := store.ForSession(ctx, lease.SessionID)
	if err != nil {
		return err
	}
	if !ok || active.ID != lease.ID {
		return nil
	}
	_, err = reconcileRecoveredWholeSetLease(ctx, loop, store, lease, triggers)
	return err
}
