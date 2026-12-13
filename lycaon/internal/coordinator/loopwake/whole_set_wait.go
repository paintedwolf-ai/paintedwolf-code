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
	maxGenerationCommitAttempts      = 4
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
			Outcome: string(workeroutcomes.WaitInterruptDecision),
			Handles: workerRoundHandles(proj.AskingWorkers),
			Report:  workerDecisionPendingReport,
		}, true
	case workeroutcomes.WaitInterruptPrerequisiteAction:
		return awaitstore.Condition{
			Kind:    string(workeroutcomes.WaitInterruptPrerequisiteAction),
			Outcome: string(workeroutcomes.WaitInterruptPrerequisiteAction),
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

func reconcileRecoveredWholeSetLease(
	ctx context.Context,
	loop *WaitSubscriptions,
	store *awaitstore.Store,
	lease awaitstore.Lease,
	triggers []WaitTrigger,
) (bool, error) {
	if strings.TrimSpace(lease.WorkerJobID) != "" || !waitSubscribesAllWorkersIdle(triggers) {
		return false, nil
	}
	if waitDeadlineExpired(loop, lease) || !loop.Cycles.hasWorkerStateSource() {
		return false, nil
	}
	for range maxGenerationCommitAttempts {
		proj, hasGen, err := loop.Cycles.WholeSetWait(ctx, lease.SessionID, "")
		if err != nil || !proj.Known {
			return false, nil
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
			return false, nil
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
			continue
		}
		if settleErr != nil {
			return false, settleErr
		}
		if won {
			loop.resumeResolvedLease(ctx, lease, winner)
			return true, nil
		}
		return false, nil
	}
	return false, nil
}
