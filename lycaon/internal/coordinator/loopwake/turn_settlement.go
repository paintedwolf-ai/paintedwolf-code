package loopwake

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
)

// TurnOrigin identifies whether a turn was initiated by a user prompt or by the host loop.
type TurnOrigin string

const (
	TurnOriginUser TurnOrigin = "user"
	TurnOriginHost TurnOrigin = "host"
)

// SleepHoldKind classifies why a session sleep was armed so wake routing can
// distinguish a stale idle-after-host sleep from a genuine human, approval,
// host-obligation, workflow-obligation, or explicit wait lease.
type SleepHoldKind string

const (
	SleepHoldNone               SleepHoldKind = ""
	SleepHoldExplicitWait       SleepHoldKind = "explicit_wait"
	SleepHoldParkedProgram      SleepHoldKind = "parked_program"
	SleepHoldPendingAsk         SleepHoldKind = "pending_ask"
	SleepHoldHumanApproval      SleepHoldKind = "human_approval"
	SleepHoldHostObligation     SleepHoldKind = "host_obligation"
	SleepHoldWorkflowObligation SleepHoldKind = "workflow_obligation"
	SleepHoldIdleAfterHost      SleepHoldKind = "idle_after_host"
)

const idleAfterHostReason = "awaiting user after idle host turn"

// SleepRecord is the structured, body-free record of a session's active sleep
// or hold decision.
type SleepRecord struct {
	Armed              bool
	Kind               SleepHoldKind
	Origin             TurnOrigin
	HoldOwner          SleepMover
	Trigger            string
	LeaseID            string
	TurnID             string
	Tool               string
	ToolCallID         string
	DecisionReason     string
	Triggers           []WaitTrigger
	Until              time.Time
	ObservedGeneration int64
	HasGeneration      bool
}

// TurnSettlementFacts carries typed ownership, eligibility, and
// outstanding-work facts from turn settlement into OnTurnComplete.
type TurnSettlementFacts struct {
	Origin                      TurnOrigin
	TurnID                      string
	RunID                       string
	IntentID                    string
	CloseoutID                  string
	OrdinarySettled             *bool
	ReportedBlocker             bool
	SideReply                   bool
	ForcedCloseout              bool
	HasLiveDependency           bool
	OpenRequiredProgress        bool
	ProgressReadUnknown         bool
	CloseoutBlocked             bool
	ExplicitStop                bool
	ObservedWorkerGeneration    int64
	HasObservedWorkerGeneration bool
	ProgressSessionID           string
	ProgressVersion             int64
	HasProgressVersion          bool
	Workers                     *workeroutcomes.EligibilityInputs
}

func (l *Waits) nowUTC() time.Time {
	if l != nil && l.Subscriptions != nil {
		return l.Subscriptions.clock().Now().UTC()
	}
	return time.Now().UTC()
}

// ActiveSleepRecord returns the structured metadata for the session's active
// sleep, if armed.
func (l *Waits) ActiveSleepRecord(sessionID string) (SleepRecord, bool) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return SleepRecord{}, false
	}
	value, ok := l.sleep.Load(sessionID)
	if !ok {
		return SleepRecord{}, false
	}
	st := value.(*sessionSleep)
	st.mu.Lock()
	defer st.mu.Unlock()
	if !sleepArmedLocked(st, l.nowUTC()) {
		return SleepRecord{}, false
	}
	return SleepRecord{
		Armed:              true,
		Kind:               st.holdKind,
		Origin:             st.origin,
		HoldOwner:          st.mover,
		Trigger:            st.trigger,
		LeaseID:            st.leaseID,
		TurnID:             st.turnID,
		Tool:               st.caller.tool,
		ToolCallID:         st.caller.toolCallID,
		DecisionReason:     st.reason,
		Triggers:           append([]WaitTrigger(nil), st.waitTriggers...),
		Until:              st.until,
		ObservedGeneration: st.observedGen,
		HasGeneration:      st.hasObservedGen,
	}, true
}

// isExplicitlyStopped reports whether the session was stopped by an explicit
// user stop and has not been resumed by a subsequent user prompt.
func (l *Waits) isExplicitlyStopped(sessionID string) bool {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	value, ok := l.sleep.Load(sessionID)
	if !ok {
		return false
	}
	st := value.(*sessionSleep)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.explicitlyStopped
}

// hasActiveGenuineHold reports whether a live pending ask, human approval, or
// host obligation currently owns the session.
func (l *Waits) hasActiveGenuineHold(ctx context.Context, sessionID string) bool {
	if l == nil || l.Facts == nil {
		return false
	}
	return l.Facts.sessionHasPendingUserInput(ctx, sessionID) ||
		l.Facts.sessionHumanApprovalAwaiting(ctx, sessionID) ||
		l.Facts.sessionHostObligationHeld(ctx, sessionID)
}

// activeGenuineHoldKind returns the active genuine hold kind, if any.
func (l *Waits) activeGenuineHoldKind(ctx context.Context, sessionID string) (SleepHoldKind, error) {
	if l == nil || l.Facts == nil {
		return SleepHoldNone, nil
	}
	source := l.Facts.loopDeps().WorkflowSource
	if source == nil {
		return SleepHoldNone, nil
	}
	if _, vars, err := l.Facts.activeRunAndVarsStrict(ctx, sessionID); err != nil {
		return SleepHoldNone, err
	} else if vars != nil && scaffoldvars.HasPendingUserInput(vars) {
		return SleepHoldPendingAsk, nil
	}
	if awaiting, err := source.Approvals.HumanApprovalAwaiting(ctx, sessionID); err != nil {
		return SleepHoldNone, err
	} else if awaiting {
		return SleepHoldHumanApproval, nil
	}
	if held, err := source.Obligations.HostObligationHeld(ctx, sessionID); err != nil {
		return SleepHoldNone, err
	} else if held {
		return SleepHoldHostObligation, nil
	}
	return SleepHoldNone, nil
}

// isStaleIdleAfterHostSleep reports whether the session's currently armed sleep
// is an idle-after-host user sleep with no active durable wait lease and no
// genuine ask, approval, or host obligation hold.
func (l *Waits) isStaleIdleAfterHostSleep(ctx context.Context, sessionID string) (bool, error) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return false, nil
	}
	if l.hasActiveGenuineHold(ctx, sessionID) {
		return false, nil
	}
	if active, err := l.hasActiveCoordinatorLease(ctx, sessionID); err != nil || active {
		return false, err
	}
	value, ok := l.sleep.Load(sessionID)
	if !ok {
		return false, nil
	}
	st := value.(*sessionSleep)
	st.mu.Lock()
	defer st.mu.Unlock()
	return sleepArmedLocked(st, l.nowUTC()) && st.holdKind == SleepHoldIdleAfterHost, nil
}

// clearStaleGenuineHoldSleep breaks an armed genuine-hold sleep when its
// underlying hold condition has already been released.
func (l *Waits) clearStaleGenuineHoldSleep(ctx context.Context, sessionID string) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	value, ok := l.sleep.Load(sessionID)
	if !ok {
		return
	}
	st := value.(*sessionSleep)
	st.mu.Lock()
	kind := st.holdKind
	armed := sleepArmedLocked(st, l.nowUTC())
	st.mu.Unlock()
	if !armed {
		return
	}
	switch kind {
	case SleepHoldPendingAsk:
		if !l.Facts.sessionHasPendingUserInput(ctx, sessionID) {
			l.breakSleep(ctx, sessionID, "pending_ask_released", false)
		}
	case SleepHoldHumanApproval:
		if !l.Facts.sessionHumanApprovalAwaiting(ctx, sessionID) {
			l.breakSleep(ctx, sessionID, "human_approval_released", false)
		}
	case SleepHoldHostObligation:
		if !l.Facts.sessionHostObligationHeld(ctx, sessionID) {
			l.breakSleep(ctx, sessionID, "host_obligation_released", false)
		}
	default:
	}
}

func (l *Waits) cancelIdleAfterHostSleep(ctx context.Context, sessionID, reason string) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	value, ok := l.sleep.Load(sessionID)
	if !ok {
		return
	}
	st := value.(*sessionSleep)
	st.mu.Lock()
	isIdle := st.armed && st.holdKind == SleepHoldIdleAfterHost
	st.mu.Unlock()
	if isIdle {
		l.breakSleep(ctx, sessionID, reason, false)
	}
}

func (l *Waits) evaluateTurnSettlementWorkers(
	ctx context.Context,
	sessionID string,
	facts TurnSettlementFacts,
) (workeroutcomes.EligibilityInputs, bool, error) {
	if facts.Workers != nil {
		elig := *facts.Workers
		if !elig.Known {
			return elig, false, unknownReadError(elig.Unknown, elig.Unknown, sessionID, "worker state unknown at turn settlement")
		}
		return elig, true, nil
	}
	reading, hasGen, err := l.Cycles.ReadParent(ctx, sessionID)
	if err != nil || !reading.Known {
		return workeroutcomes.EligibilityInputs{
			CoordinatorSessionID: sessionID,
			Known:                false,
			Unknown:              unknownReadError(err, reading.Unknown, sessionID, "parent worker reading failed at turn settlement"),
		}, false, err
	}
	return reading.EligibilityInputs(0, facts.RunID, ""), hasGen, nil
}

func workersEligibleForOrdinarySettlement(elig workeroutcomes.EligibilityInputs) bool {
	if !elig.Known || !elig.WholeSet.Known || !elig.WholeSet.Satisfied {
		return false
	}
	ob := elig.Obligations
	if ob.HasActiveWork || ob.HasAskingDecisions || ob.HasActionablePrerequisites ||
		ob.HasPendingDeliveries || ob.HasUnaccountedResults || ob.HasUnresolvedOverlays {
		return false
	}
	return true
}

func hasLiveWorkerDependency(elig workeroutcomes.EligibilityInputs) bool {
	if !elig.Known || !elig.WholeSet.Known {
		return false
	}
	return elig.Obligations.HasActiveWork || elig.Obligations.HasPendingDeliveries ||
		len(elig.WholeSet.OutstandingWorkers) > 0 || len(elig.WholeSet.OutstandingDeliveryJobs) > 0
}

func hasActionableRemainingWork(facts TurnSettlementFacts, elig workeroutcomes.EligibilityInputs) bool {
	if facts.OpenRequiredProgress {
		return true
	}
	if !elig.Known {
		return false
	}
	ob := elig.Obligations
	return ob.HasUnaccountedResults || ob.HasUnresolvedOverlays ||
		ob.HasAskingDecisions || ob.HasActionablePrerequisites
}

func idleSettlementGuard(sessionID string, facts TurnSettlementFacts, elig workeroutcomes.EligibilityInputs, hasGen bool) awaitstore.IdleSettlementGuard {
	progressSessionID := strings.TrimSpace(facts.ProgressSessionID)
	if progressSessionID == "" {
		progressSessionID = strings.TrimSpace(sessionID)
	}
	return awaitstore.IdleSettlementGuard{
		ParentSessionID:         strings.TrimSpace(sessionID),
		ExpectedWorkerGen:       elig.WorkerGeneration,
		CheckWorkerGen:          hasGen,
		ProgressSessionID:       progressSessionID,
		ExpectedProgressVersion: facts.ProgressVersion,
		CheckProgressVersion:    facts.HasProgressVersion,
	}
}

func (l *Waits) hasActiveCoordinatorLease(ctx context.Context, sessionID string) (active bool, err error) {
	store := l.Subscriptions.durableWaitStore()
	if store == nil {
		return false, nil
	}
	lease, found, err := store.ForSession(ctx, sessionID)
	if err != nil {
		return false, err
	}
	return found && strings.TrimSpace(lease.WorkerJobID) == "" && !l.Subscriptions.endings.overtaken(lease), nil
}

// OnTurnComplete decides whether the completed turn settles or continues based
// on typed ownership, active holds, durable leases, and worker/progress
// eligibility facts.
func (l *Waits) OnTurnComplete(ctx context.Context, sessionID string, facts TurnSettlementFacts) UserTurnContinuation {
	if l == nil {
		return UserTurnSettled
	}
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	waited := st.waitThisTurn
	st.waitThisTurn = false
	st.mu.Unlock()
	if waited {
		loopLogSleepDecision(sessionID, "turn_complete_wait", sleepLogFields{
			origin:  facts.Origin,
			trigger: "wait_tool",
			turnID:  facts.TurnID,
			reason:  "wait() called",
		})
		return UserTurnContinues
	}
	if facts.ExplicitStop {
		loopLogSleepDecision(sessionID, "turn_complete_stopped", sleepLogFields{
			origin:  facts.Origin,
			trigger: "explicit_stop",
			turnID:  facts.TurnID,
			reason:  "explicit stop",
		})
		return UserTurnSettled
	}
	if activeLease, leaseErr := l.hasActiveCoordinatorLease(ctx, sessionID); leaseErr != nil {
		loopLogSleepDecision(sessionID, "turn_complete_lease_unknown", sleepLogFields{
			origin:  facts.Origin,
			trigger: "turn_settlement",
			turnID:  facts.TurnID,
			reason:  "durable wait lease unreadable",
		})
		return l.retrySettlement(ctx, sessionID, facts, leaseErr)
	} else if activeLease {
		loopLogSleepDecision(sessionID, "turn_complete_preserve_lease", sleepLogFields{
			origin:  facts.Origin,
			trigger: "existing_lease",
			turnID:  facts.TurnID,
			reason:  "preserving active durable wait lease",
		})
		return UserTurnContinues
	}
	if cr := l.cacheRefreshManager(); cr != nil {
		cr.CancelSession(strings.TrimSpace(sessionID))
	}
	if l.parkForActiveHoldWithMeta(ctx, sessionID, facts.Origin, facts.TurnID) {
		return UserTurnContinues
	}

	elig, hasGen, readErr := l.evaluateTurnSettlementWorkers(ctx, sessionID, facts)
	cycleIdle := readErr == nil && elig.Known && elig.WholeSet.Known && elig.WholeSet.Satisfied

	// Unmet phase obligations re-arm a workflow wake instead of the awaiting-user park.
	obligationsOpen := false
	if cycleIdle {
		if obligationsOpen, readErr = l.Facts.workflowObligationsOpen(ctx, sessionID); readErr != nil {
			return l.retrySettlement(ctx, sessionID, facts, readErr)
		}
	}
	if obligationsOpen {
		overlayPromoteDue := l.Subscriptions.overlayMayBeDue(ctx, sessionID)
		l.enterSleep(ctx, sessionID, sleepArm{
			until:          l.nowUTC().Add(defaultWorkflowObligationInterval),
			reason:         "workflow obligations open",
			triggers:       WorkflowObligationWaitTriggers(overlayPromoteDue),
			mover:          SleepMoverHost,
			holdKind:       SleepHoldWorkflowObligation,
			origin:         facts.Origin,
			trigger:        "workflow_obligation",
			turnID:         facts.TurnID,
			observedGen:    elig.WorkerGeneration,
			hasObservedGen: hasGen,
		})
		return UserTurnContinues
	}

	workerEligible := readErr == nil && workersEligibleForOrdinarySettlement(elig)
	if facts.HasObservedWorkerGeneration && hasGen && elig.WorkerGeneration != facts.ObservedWorkerGeneration {
		// Observed worker generation already advanced since eligibility was computed.
		workerEligible = false
	}
	otherwiseEligible := workerEligible &&
		!facts.CloseoutBlocked &&
		!facts.SideReply &&
		!facts.HasLiveDependency &&
		!facts.OpenRequiredProgress &&
		!facts.ProgressReadUnknown &&
		(facts.OrdinarySettled == nil || *facts.OrdinarySettled)
	hasPendingLoopWakes := l.Nudges != nil && l.Nudges.HasPendingLoopWakes(sessionID)
	ordinaryEligible := otherwiseEligible && !hasPendingLoopWakes

	if otherwiseEligible && hasPendingLoopWakes {
		return UserTurnSettleOnQuiescence
	}
	if facts.ReportedBlocker && facts.HasProgressVersion && workerEligible && facts.HasObservedWorkerGeneration && hasGen &&
		!facts.HasLiveDependency && !facts.ProgressReadUnknown && !hasPendingLoopWakes {
		return UserTurnReportDelivered
	}
	if facts.Origin == TurnOriginHost && ordinaryEligible {
		return l.installIdleAfterHostSleep(ctx, sessionID, facts, elig, hasGen)
	}
	if !ordinaryEligible {
		return l.resolveIneligibleTurnComplete(ctx, sessionID, facts, elig, readErr)
	}
	if l.Nudges != nil {
		l.Nudges.ResetSettlement(sessionID)
	}
	return UserTurnSettled
}

func (l *Waits) resolveIneligibleTurnComplete(
	ctx context.Context,
	sessionID string,
	facts TurnSettlementFacts,
	elig workeroutcomes.EligibilityInputs,
	readErr error,
) UserTurnContinuation {
	if facts.SideReply {
		loopLogSleepDecision(sessionID, "turn_complete_side_reply", sleepLogFields{
			origin:  facts.Origin,
			trigger: "side_reply",
			turnID:  facts.TurnID,
			reason:  "side reply settled without completing assignment",
		})
		// Preserve and schedule assignment continuation when open work remains
		// with no live worker, lease, or pending wake owning the next turn.
		if l.Nudges != nil && !l.Nudges.HasPendingLoopWakes(sessionID) &&
			!hasLiveWorkerDependency(elig) && !facts.HasLiveDependency &&
			hasActionableRemainingWork(facts, elig) {
			if next := l.Nudges.scheduleSettlementContinuation(ctx, sessionID, facts, elig); next == UserTurnContinuationExhausted {
				return next
			}
		}
		return UserTurnSettled
	}
	if facts.Origin == TurnOriginHost {
		loopLogSleepDecision(sessionID, "turn_complete_no_park", sleepLogFields{
			origin:  facts.Origin,
			trigger: "turn_settlement",
			turnID:  facts.TurnID,
			reason:  "host turn ineligible for idle settlement",
		})
	}
	// An unread state is neither idle nor busy: the settlement is held until the
	// store answers, and reported if only a repair can make it readable.
	if readErr != nil || !elig.Known || facts.ProgressReadUnknown {
		if NeedsRepair(readErr) || elig.Unknown != nil && NeedsRepair(elig.Unknown) {
			return UserTurnReadFailed
		}
		if l.Nudges != nil && l.Nudges.HasPendingLoopWakes(sessionID) {
			return UserTurnSettleOnQuiescence
		}
		if l.Nudges != nil && (l.Nudges.Turns.loopDeps().RunPrompt != nil || l.Nudges.loopDeps().OnStateNeedsRepair != nil) {
			cause := readErr
			if cause == nil && elig.Unknown != nil {
				cause = elig.Unknown
			}
			if cause == nil {
				cause = fmt.Errorf("settlement state read unknown")
			}
			if facts.ReportedBlocker {
				return l.Nudges.RetrySettlementCheck(sessionID, cause)
			}
			pending := newSettlementWake(facts.RunID)
			return l.Nudges.retrySettlementRead(sessionID, &pending, cause)
		}
		return UserTurnContinues
	}
	// Only schedule work that has no other wake owner.
	if l.Nudges != nil && !hasLiveWorkerDependency(elig) && !facts.HasLiveDependency &&
		!facts.CloseoutBlocked && !facts.ForcedCloseout && hasActionableRemainingWork(facts, elig) {
		// A queued wake can be consumed without starting a successor turn.
		if l.Nudges.HasPendingLoopWakes(sessionID) {
			return UserTurnSettleOnQuiescence
		}
		return l.Nudges.scheduleSettlementContinuation(ctx, sessionID, facts, elig)
	}
	return UserTurnContinues
}

func (l *Waits) installIdleAfterHostSleep(
	ctx context.Context,
	sessionID string,
	facts TurnSettlementFacts,
	elig workeroutcomes.EligibilityInputs,
	hasGen bool,
) UserTurnContinuation {
	store := l.Subscriptions.durableWaitStore()
	guard := idleSettlementGuard(sessionID, facts, elig, hasGen)
	if l.idleArmHook != nil {
		l.idleArmHook("before_tx_verify")
	}
	if store != nil && (guard.CheckWorkerGen || guard.CheckProgressVersion) {
		if err := store.VerifyIdleSettlement(ctx, guard); err != nil {
			if !idleVersionChanged(err) {
				return l.retryIdleSettlementRead(ctx, sessionID, facts, err)
			}
			return l.drainAfterIdleRace(ctx, sessionID, facts, elig, "pre_register_version_changed")
		}
	}
	overlayPromoteDue := l.Subscriptions.overlayMayBeDue(ctx, sessionID)
	l.enterSleep(ctx, sessionID, sleepArm{
		until:          l.nowUTC().Add(l.Facts.sessionLimits(ctx, sessionID).CoordinatorMaxSleep()),
		reason:         idleAfterHostReason,
		triggers:       AwaitUserWaitTriggers(overlayPromoteDue),
		mover:          SleepMoverUser,
		holdKind:       SleepHoldIdleAfterHost,
		origin:         TurnOriginHost,
		trigger:        "turn_settlement",
		turnID:         facts.TurnID,
		observedGen:    elig.WorkerGeneration,
		hasObservedGen: hasGen,
	})
	if l.idleArmHook != nil {
		l.idleArmHook("after_register")
	}
	// A drain can finish without starting a successor. Keep settlement until it clears.
	if l.Nudges.HasPendingLoopWakes(sessionID) {
		l.cancelIdleAfterHostSleep(ctx, sessionID, "pending_wake")
		l.Nudges.flushDeferredNudges(ctx, sessionID)
		l.Nudges.schedulePendingDrain(ctx, sessionID, true)
		return UserTurnSettleOnQuiescence
	}
	obsolete, readErr := l.idleProjectionBecameObsolete(ctx, sessionID, store, guard, hasGen, elig.WorkerGeneration)
	if readErr != nil {
		l.cancelIdleAfterHostSleep(ctx, sessionID, "idle_state_unreadable")
		return l.retryIdleSettlementRead(ctx, sessionID, facts, readErr)
	}
	if obsolete {
		l.cancelIdleAfterHostSleep(ctx, sessionID, "idle_version_changed")
		return l.drainAfterIdleRace(ctx, sessionID, facts, elig, "post_register_version_changed")
	}
	if l.Nudges != nil {
		l.Nudges.ResetSettlement(sessionID)
	}
	return UserTurnSettled
}

func (l *Waits) idleProjectionBecameObsolete(
	ctx context.Context,
	sessionID string,
	store *awaitstore.Store,
	guard awaitstore.IdleSettlementGuard,
	hasGen bool,
	observedGen int64,
) (obsolete bool, readErr error) {
	if store != nil && (guard.CheckWorkerGen || guard.CheckProgressVersion) {
		if err := store.VerifyIdleSettlement(ctx, guard); err != nil {
			if !idleVersionChanged(err) {
				return false, err
			}
			return true, nil
		}
	}
	after, _, err := l.Cycles.ReadParent(ctx, sessionID)
	if err != nil {
		return false, err
	}
	if !after.Known {
		return true, nil
	}
	if hasGen && after.Generation != observedGen {
		return true, nil
	}
	return !workersEligibleForOrdinarySettlement(after.EligibilityInputs(0, "", "")), nil
}

// idleVersionChanged reports whether an idle settlement check failed because
// a version it observed moved, rather than because state could not be read.
func idleVersionChanged(err error) bool {
	return errors.Is(err, awaitstore.ErrGenerationMismatch) || errors.Is(err, awaitstore.ErrProgressVersionMismatch)
}

// retryIdleSettlementRead holds an idle settlement whose state could not be
// read, like every other unreadable settlement.
func (l *Waits) retryIdleSettlementRead(ctx context.Context, sessionID string, facts TurnSettlementFacts, cause error) UserTurnContinuation {
	loopLogSleepDecision(sessionID, "idle_settlement_unreadable", sleepLogFields{
		origin:  facts.Origin,
		trigger: "turn_settlement",
		turnID:  facts.TurnID,
		reason:  "idle settlement state unreadable",
	})
	return l.retrySettlement(ctx, sessionID, facts, cause)
}

func (l *Waits) retrySettlement(ctx context.Context, sessionID string, facts TurnSettlementFacts, cause error) UserTurnContinuation {
	if l.Nudges == nil || (l.Nudges.Turns.loopDeps().RunPrompt == nil && l.Nudges.loopDeps().OnStateNeedsRepair == nil) {
		return UserTurnContinues
	}
	pending := newSettlementWake(facts.RunID)
	return l.Nudges.retrySettlementRead(sessionID, &pending, cause)
}

func (l *Waits) drainAfterIdleRace(ctx context.Context, sessionID string, facts TurnSettlementFacts, elig workeroutcomes.EligibilityInputs, reason string) UserTurnContinuation {
	loopLogSleepDecision(sessionID, "idle_settlement_aborted", sleepLogFields{
		origin:  facts.Origin,
		trigger: "turn_settlement",
		turnID:  facts.TurnID,
		reason:  reason,
	})
	if l.Nudges != nil {
		l.Nudges.flushDeferredNudges(ctx, sessionID)
		if l.Nudges.HasPendingLoopWakes(sessionID) {
			l.Nudges.schedulePendingDrain(ctx, sessionID, true)
			return UserTurnSettleOnQuiescence
		}
		if l.Nudges.Turns.loopDeps().RunPrompt == nil {
			return UserTurnStale
		}
		if next := l.Nudges.scheduleSettlementContinuation(ctx, sessionID, facts, elig); next != UserTurnSettled {
			return next
		}
	}
	return UserTurnStale
}
