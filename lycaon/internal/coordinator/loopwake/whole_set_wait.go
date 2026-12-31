package loopwake

import (
	"context"
	"errors"
	"strings"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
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

// A worker wait may select names for the next completion, all workers for
// idleness, or both. Only the next-completion alternative can narrow the set.
type workerWait struct {
	next, all bool
	holdIdle  bool
	handles   []string
}

func workerSubscription(triggers []WaitTrigger, handles []string) workerWait {
	return workerWait{next: waitSubscribesNextWorkerDone(triggers), all: waitSubscribesAllWorkersIdle(triggers), handles: handles}
}

// A held notice can outlive its round. Match it against the job in the
// reading whose generation guards the wait's settlement.
func (w workerWait) notice(in waitMatchInput) (awaitstore.Condition, bool) {
	if !in.hasGeneration || in.nameUnread || !in.WholeSet.UnsettledJob(in.Worker, in.Subject) {
		return awaitstore.Condition{}, false
	}
	handle := in.workerHandle(in.Subject)
	var trigger WaitTrigger
	switch {
	case w.next && handleMatches(w.handles, handle):
		trigger = WaitTriggerNextWorkerDone
	case w.all:
		trigger = WaitTriggerAllWorkersIdle
	default:
		return awaitstore.Condition{}, false
	}
	outcome := awaitstore.OutcomeNotice
	if in.Wake == anchor.WorkerMessageReceived {
		outcome = awaitstore.OutcomeMessage
	}
	return awaitstore.Condition{Kind: string(trigger), Handles: []string{handle}, Outcome: outcome}, true
}

// condition judges the same interruption rules at admission, on a live
// completion and during recovery. Only a live event can name the worker that
// just finished. A named snapshot asks about that worker's current round.
func (w workerWait) condition(proj workeroutcomes.WholeSetProjection, reports workeroutcomes.WaitReports, event *waitMatchInput) (awaitstore.Condition, bool) {
	if !w.all && !w.next {
		return awaitstore.Condition{}, false
	}
	if !w.all {
		proj = proj.SelectInterruptions(w.handles)
	}
	if w.next && proj.InterruptReason != workeroutcomes.WaitInterruptDecision {
		var handle string
		if event == nil {
			if len(w.handles) > 0 {
				handle = proj.NamedCompletion(w.handles, "", "")
			}
		} else if id := strings.TrimSpace(event.CompletingJobID); id != "" {
			if len(w.handles) == 0 {
				handle = event.workerHandle(id)
			} else if !proj.Known && !event.hasGeneration && !event.nameUnread {
				if candidate := event.workerHandle(id); handleMatches(w.handles, candidate) {
					handle = candidate
				}
			} else if event.hasGeneration && !event.nameUnread {
				handle = proj.NamedCompletion(w.handles, event.Worker, id)
			}
		}
		if handle != "" {
			return awaitstore.Condition{Kind: string(WaitTriggerNextWorkerDone), Handles: []string{handle}, Outcome: awaitstore.OutcomeSatisfied}, true
		}
	}
	kind := string(proj.InterruptReason)
	var report string
	switch proj.InterruptReason {
	case workeroutcomes.WaitInterruptUnknown:
		return awaitstore.Condition{}, false
	case workeroutcomes.WaitInterruptNone:
		if w.holdIdle || !proj.Satisfied {
			return awaitstore.Condition{}, false
		}
		if w.all {
			return awaitstore.Condition{Kind: string(WaitTriggerAllWorkersIdle), Outcome: awaitstore.OutcomeSatisfied, Report: reports.AllIdle}, true
		}
		if event == nil && len(w.handles) == 0 {
			return awaitstore.Condition{Kind: string(WaitTriggerNextWorkerDone), Outcome: awaitstore.OutcomeSatisfied, Report: reports.DispatchedFinished}, true
		}
		return awaitstore.Condition{}, false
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
	return cond.Kind == string(WaitTriggerNextWorkerDone) || cond.Kind == string(WaitTriggerAllWorkersIdle) || cond.Kind == workerDecisionNeededKind || workeroutcomes.WaitInterruptReason(cond.Kind).Interrupts()
}

func wholeSetDirectOutcome(
	ctx context.Context,
	loop *WaitSubscriptions,
	sessionID string,
	triggers []WaitTrigger,
	request waitRequest,
) (*awaitstore.Condition, *awaitstore.ParentGenerationGuard, error) {
	sub := workerSubscription(triggers, request.WorkerHandles)
	sub.holdIdle = request.workflow.holdIdle(sub.all && request.ExplicitConditions)
	if request.workflow.mustPark() || (!sub.next && !sub.all) {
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
	if cond, ok := sub.condition(proj, loop.waitReports, nil); ok {
		return &cond, guard, nil
	}
	return nil, guard, nil
}

func waitImmediateCondition(winner awaitstore.Condition, triggerNames []string) (string, error) {
	if winner.Kind == string(WaitTriggerAllWorkersIdle) || (winner.Kind == string(WaitTriggerNextWorkerDone) && len(winner.Handles) == 0) {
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
	sub := workerSubscription(triggers, conditionTargets(lease.Conditions, WaitTriggerNextWorkerDone).filter())
	if strings.TrimSpace(lease.WorkerJobID) != "" || (!sub.next && !sub.all) {
		return recoveredWholeSetUnchanged, nil
	}
	if recoveryLeaseInactive(ctx, loop, lease) {
		return recoveredWholeSetUnchanged, nil
	}
	workflow, err := loop.Facts.waitWorkflow(ctx, lease.SessionID)
	if err != nil {
		return recoveredWholeSetNeedsRecheck, err
	}
	if workflow.mustPark() {
		return recoveredWholeSetUnchanged, nil
	}
	sub.holdIdle = workflow.holdIdle(sub.all)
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
		winner, ok := sub.condition(proj, loop.waitReports, nil)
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
