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
	allWorkersIdleSatisfiedReport    = "No working or asking rounds remain."
	workerDecisionNeededKind         = "worker_decision_needed"
	workerDecisionPendingReport      = "A worker decision is pending."
	prerequisiteActionRequiredReport = "A dependent worker is held on a failed or rejected prerequisite."
	workerStateUnknownCode           = "WORKER_STATE_UNKNOWN"
	workerStateUnknownRecoveryReport = "Worker state needs repair before this wait can be judged."
	maxGenerationCommitAttempts      = 4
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
	case workeroutcomes.WaitInterruptInstructions:
		return awaitstore.Condition{
			Kind:    string(proj.InterruptReason),
			Outcome: awaitstore.Outcome(proj.InterruptReason),
			Handles: workerRoundHandles(proj.BlockedByInstructions),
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
	case string(WaitTriggerAllWorkersIdle), workerDecisionNeededKind, string(workeroutcomes.WaitInterruptInstructions), string(workeroutcomes.WaitInterruptPrerequisiteAction):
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
