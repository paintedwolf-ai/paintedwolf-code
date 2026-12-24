package loopwake

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/pkg/api"
)

type AdmissionDeps struct {
	GetSession           func(ctx context.Context, sessionID string) (*api.Session, error)
	IsCoordinatorSession func(ctx context.Context, sess *api.Session) bool
	IsEscalated          func(sessionID string) bool
	Limits               func(context.Context, *api.Session) (settings.SessionLimits, error)
}
type Admission struct {
	depsMu          sync.RWMutex
	deps            AdmissionDeps
	budget          sync.Map
	promptExecution sync.Map
	Turns           *HostTurns
	Nudges          *Nudges
	Facts           *SessionFacts
	Waits           *Waits
}

func (l *Admission) setDeps(deps AdmissionDeps) { l.depsMu.Lock(); l.deps = deps; l.depsMu.Unlock() }
func (l *Admission) loopDeps() AdmissionDeps {
	if l == nil {
		return AdmissionDeps{}
	}
	l.depsMu.RLock()
	defer l.depsMu.RUnlock()
	return l.deps
}
func (l *Admission) BeginPromptExecution(ctx context.Context, sessionID string) func() {
	if l == nil {
		return func() {}
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return func() {}
	}
	token := &promptExecutionToken{}
	l.promptExecution.Store(sessionID, token)
	if l.Waits != nil {
		l.Waits.sleep.dropBrokenArm(sessionID)
	}
	return func() {
		if !l.promptExecution.CompareAndDelete(sessionID, token) {
			return
		}
		l.Nudges.schedulePendingDrain(context.WithoutCancel(ctx), sessionID, true)
	}
}
func (l *Admission) PromptExecutionActive(sessionID string) bool {
	if l == nil {
		return false
	}
	_, ok := l.promptExecution.Load(strings.TrimSpace(sessionID))
	return ok
}

func (l *Admission) ShouldLoopWake(ctx context.Context, sessionID string, wake anchor.ID) (bool, string, error) {
	_, reason, err := l.decision(ctx, sessionID, dispatchWake)
	switch reason {
	case "":
		return true, "", err
	case api.WakeReasonTurnBlocked:
		return false, "execution_failed", err
	case api.WakeReasonPromptActive:
		return false, "session_busy", err
	case api.WakeReasonLoopDisabled:
		return false, "feature_disabled", err
	case api.WakeReasonWorkerCycle, api.WakeReasonHumanApprovalAwaiting, api.WakeReasonHostObligationHeld,
		api.WakeReasonPendingUserInput, api.WakeReasonActiveHold, api.WakeReasonWorkflowTerminal,
		api.WakeReasonNonActionable, api.WakeReasonBatchClosed, api.WakeReasonTurnRearm,
		api.WakeReasonNoRequest, api.WakeReasonWrongSessionRole, api.WakeReasonEscalated,
		api.WakeReasonPolicyDenied, api.WakeReasonStaleBatch, api.WakeReasonPrecedenceBusy,
		api.WakeReasonJobTerminal, api.WakeReasonBudgetExhausted, api.WakeReasonSessionClosed,
		api.WakeReasonSessionMissing, api.WakeReasonNoActiveRun, api.WakeReasonLookupFailed,
		api.WakeReasonPromptInterrupted, api.WakeReasonUserStopped, api.WakeReasonRewound,
		api.WakeReasonTurnSettled, api.WakeReasonDefect:
		return false, string(reason), err
	default:
		if err != nil {
			return false, string(reason), err
		}
		return false, string(reason), fmt.Errorf("loopwake: unknown wake reason %q", reason)
	}
}

type admissionPurpose uint8

const (
	dispatchWake admissionPurpose = iota
	planContinuation
)

func (l *Admission) decision(ctx context.Context, sessionID string, purpose admissionPurpose) (api.WakeState, api.WakeReason, error) {
	if purpose == dispatchWake && l.Turns.hostTurnBlocked(ctx, sessionID) {
		return api.WakeStateDeferred, api.WakeReasonTurnBlocked, nil
	}
	deps := l.loopDeps()
	if deps.GetSession == nil {
		return api.WakeStateDropped, api.WakeReasonLookupFailed, nil
	}
	sess, err := deps.GetSession(ctx, sessionID)
	if errors.Is(err, store.ErrSessionNotFound) {
		return api.WakeStateDropped, api.WakeReasonSessionMissing, nil
	}
	if err != nil {
		return api.WakeStateDropped, api.WakeReasonLookupFailed, err
	}
	if sess == nil {
		return api.WakeStateDropped, api.WakeReasonSessionMissing, nil
	}
	limits, err := deps.Limits(ctx, sess)
	if err != nil {
		return api.WakeStateDropped, api.WakeReasonLookupFailed, err
	}
	if !limits.CoordinatorLoopEnabled() {
		return api.WakeStateDenied, api.WakeReasonLoopDisabled, nil
	}
	if deps.IsCoordinatorSession != nil && !deps.IsCoordinatorSession(ctx, sess) {
		return api.WakeStateDenied, api.WakeReasonWrongSessionRole, nil
	}
	if deps.IsEscalated != nil && deps.IsEscalated(sessionID) {
		return api.WakeStateDenied, api.WakeReasonEscalated, nil
	}
	if purpose == dispatchWake && l.PromptExecutionActive(sessionID) {
		return api.WakeStateDeferred, api.WakeReasonPromptActive, nil
	}
	source := l.Facts.loopDeps().WorkflowSource
	if source == nil || source.Runs == nil {
		return api.WakeStateDropped, api.WakeReasonNoActiveRun, nil
	}
	run, err := source.Runs.ActiveBySession(ctx, sessionID)
	if err != nil {
		return api.WakeStateDropped, api.WakeReasonLookupFailed, err
	}
	if run == nil || run.Status != api.WorkflowRunStatusRunning {
		return api.WakeStateDropped, api.WakeReasonNoActiveRun, nil
	}
	// A planned continuation waits for the current prompt and rechecks holds at dispatch.
	if purpose == planContinuation {
		return "", "", nil
	}
	awaiting, err := source.Approvals.HumanApprovalAwaiting(ctx, sessionID)
	if err != nil {
		return api.WakeStateDropped, api.WakeReasonLookupFailed, err
	}
	if awaiting {
		return api.WakeStateHeld, api.WakeReasonHumanApprovalAwaiting, nil
	}
	held, err := source.Obligations.HostObligationHeld(ctx, sessionID)
	if err != nil {
		return api.WakeStateDropped, api.WakeReasonLookupFailed, err
	}
	if held {
		return api.WakeStateHeld, api.WakeReasonHostObligationHeld, nil
	}
	vars, err := source.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return api.WakeStateDropped, api.WakeReasonLookupFailed, err
	}
	if scaffoldvars.HasPendingUserInput(vars) {
		return api.WakeStateHeld, api.WakeReasonPendingUserInput, nil
	}
	return "", "", nil
}
func (l *Admission) ConsumeBudget(ctx context.Context, sessionID, runID string) api.WakeReason {
	if runID == "" {
		source := l.Facts.loopDeps().WorkflowSource
		if source == nil {
			return api.WakeReasonNoActiveRun
		}
		run, err := source.Runs.ActiveBySession(ctx, sessionID)
		if err != nil {
			return api.WakeReasonLookupFailed
		}
		if run == nil {
			return api.WakeReasonNoActiveRun
		}
		runID = run.ID
	}
	deps := l.loopDeps()
	if deps.GetSession == nil {
		return api.WakeReasonLookupFailed
	}
	sess, err := deps.GetSession(ctx, sessionID)
	if errors.Is(err, store.ErrSessionNotFound) {
		return api.WakeReasonSessionMissing
	}
	if err != nil {
		return api.WakeReasonLookupFailed
	}
	if sess == nil {
		return api.WakeReasonSessionMissing
	}
	limits, err := deps.Limits(ctx, sess)
	if err != nil {
		return api.WakeReasonLookupFailed
	}
	max := limits.EffectiveMaxCoordinatorLoopCycles()
	key := loopBudgetKey{sessionID: sessionID, runID: runID}
	for {
		value, _ := l.budget.LoadOrStore(key, 0)
		count := value.(int)
		if count >= max {
			loopLogBudget(sessionID, runID, count, max, false)
			return api.WakeReasonBudgetExhausted
		}
		if l.budget.CompareAndSwap(key, count, count+1) {
			loopLogBudget(sessionID, runID, count+1, max, true)
			return ""
		}
	}
}

// AdmitAmbientWatchWake checks host/approval holds and optional workflow cycle budget for an ambient watch wake.
func (l *Admission) AdmitAmbientWatchWake(ctx context.Context, sessionID string) (allow bool, hasWorkflow bool) {
	if l == nil || l.Turns.hostTurnBlocked(ctx, sessionID) || l.PromptExecutionActive(sessionID) {
		return false, false
	}
	deps := l.loopDeps()
	if deps.GetSession == nil {
		return false, false
	}
	sess, err := deps.GetSession(ctx, sessionID)
	if err != nil || sess == nil || sess.IsWorkerChild() {
		return false, false
	}
	if deps.IsEscalated != nil && deps.IsEscalated(sessionID) {
		return false, false
	}
	if l.Facts.sessionHumanApprovalAwaiting(ctx, sessionID) || l.Facts.sessionHostObligationHeld(ctx, sessionID) {
		return false, false
	}
	run, vars, ok := l.Facts.activeRunAndVars(ctx, sessionID)
	if !ok || run == nil {
		return true, false
	}
	limits, err := deps.Limits(ctx, sess)
	if err != nil || !limits.CoordinatorLoopEnabled() || run.Status != api.WorkflowRunStatusRunning {
		return false, true
	}
	if scaffoldvars.HasPendingUserInput(vars) {
		return false, true
	}
	return l.ConsumeBudget(ctx, sessionID, run.ID) == "", true
}

type loopBudgetKey struct {
	sessionID string
	runID     string
}

// Nonzero size keeps execution tokens distinct.
type promptExecutionToken struct{ _ byte }
