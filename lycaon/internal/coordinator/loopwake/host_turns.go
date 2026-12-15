package loopwake

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

type HostTurnsDeps struct {
	DetachDispatch        func(context.Context) context.Context
	HostTurnBlocked       func(context.Context, string) bool
	HostTurnBlockedStatus func(context.Context, string) (bool, error)
	RunPrompt             func(ctx context.Context, in HostWakeActionableInput) (*promptresult.Result, error)
}
type HostTurns struct {
	depsMu              sync.RWMutex
	deps                HostTurnsDeps
	promptActive        sync.Map
	asyncDrained        chan struct{}
	asyncTurnsMu        sync.Mutex
	asyncEpoch          uint64
	asyncTurnsBySession map[string]map[*asyncTurnWork]struct{}
	Admission           *Admission
	Policy              *HostWakePolicy
	Nudges              *Nudges
	Observations        *PromptObservations
	Facts               *SessionFacts
	Subscriptions       *WaitSubscriptions
	Waits               *Waits
	Cycles              *WorkerCycles
}

func (l *HostTurns) setDeps(deps HostTurnsDeps) { l.depsMu.Lock(); l.deps = deps; l.depsMu.Unlock() }
func (l *HostTurns) loopDeps() HostTurnsDeps {
	if l == nil {
		return HostTurnsDeps{}
	}
	l.depsMu.RLock()
	defer l.depsMu.RUnlock()
	return l.deps
}
func (l *HostTurns) runPromptSync(ctx context.Context, sessionID string, pending pendingLoopWake) bool {
	ticket, finishClaim := pending.ticket.Attempt()
	pending.ticket = ticket
	defer finishClaim()
	if l.hostTurnBlocked(ctx, sessionID) {
		l.Nudges.enqueuePending(sessionID, pending)
		return false
	}
	if _, loaded := l.promptActive.LoadOrStore(sessionID, struct{}{}); loaded {
		l.Nudges.deferPromptWake(ctx, sessionID, pending)
		return false
	}
	var settlementBlockedReason api.WakeReason
	defer func() {
		if settlementBlockedReason != "" {
			if onBlocked := l.Nudges.loopDeps().OnSettlementBlocked; onBlocked != nil {
				onBlocked(ctx, sessionID, string(settlementBlockedReason))
			}
		}
	}()
	defer l.releasePromptActiveAndRedrain(ctx, sessionID)
	wake := pending.wake
	if l.Waits.isExplicitlyStopped(sessionID) {
		pending.ticket.Record(api.WakeStateDropped, api.WakeReasonUserStopped, "", "")
		return true
	}
	if l.Observations.wakeConsumed(ctx, sessionID, pending) {
		return true
	}
	if owed, err := l.Subscriptions.checkWorkerCompletion(ctx, sessionID, wake, pending.completingJobID); err != nil {
		l.Nudges.deferForReadRetry(ctx, sessionID, pending, err)
		return false
	} else if !owed {
		pending.ticket.Record(api.WakeStateDropped, api.WakeReasonTurnSettled, "", "")
		return true
	}
	if l.Admission.PromptExecutionActive(sessionID) {
		l.Nudges.deferPromptWake(ctx, sessionID, pending)
		return false
	}
	// Explicit wait delivery precedes optional workflow gates.
	if l.Subscriptions.routeWaitWake(ctx, sessionID, pending) {
		return true
	}
	state, reason, admErr := l.Admission.decision(ctx, sessionID)
	busy := state == api.WakeStateDeferred
	if busy {
		l.Nudges.deferPromptWake(ctx, sessionID, pending)
		return false
	}
	if state != "" && !busy {
		if state == api.WakeStateHeld && (isOwedParentWorkerWake(wake, pending.completingJobID) || pending.settlementContinuation) {
			l.Nudges.holdWakeUntilRelease(ctx, sessionID, pending, reason)
			l.Waits.parkForActiveHold(ctx, sessionID)
			return true
		}
		if pending.settlementContinuation && reason == api.WakeReasonLookupFailed {
			if admErr == nil {
				admErr = fmt.Errorf("continuation admission lookup failed")
			}
			l.Nudges.deferForReadRetry(ctx, sessionID, pending, admErr)
			return false
		}
		if pending.settlementContinuation {
			settlementBlockedReason = reason
		}
		pending.ticket.Record(state, reason, "", "")
		return true
	}
	if pending.completingJobID == "" && !anchor.AboutRunningWorker(wake) && !pending.env.HasWorkerDecision() {
		if admissible, readErr := l.Cycles.wakeAdmissionState(ctx, sessionID, ""); readErr != nil {
			l.Nudges.deferForReadRetry(ctx, sessionID, pending, readErr)
			return false
		} else if !admissible {
			l.Nudges.deferNudge(ctx, sessionID, pending)
			return true
		}
	}
	if reason, skip := l.Policy.hostWakeSkipReason(ctx, pending.actionableInput(sessionID)); skip {
		if reason == api.WakeReasonLookupFailed && (wake == anchor.WorkerTaskFinished || wake == anchor.LegFinished || strings.TrimSpace(pending.completingJobID) != "") {
			l.Nudges.deferForReadRetry(ctx, sessionID, pending, fmt.Errorf("host wake actionability lookup failed"))
			return false
		}
		pending.recordPolicySkip(reason)
		l.Waits.parkForActiveHold(ctx, sessionID)
		return true
	}

	runID := l.Facts.activeRunID(ctx, sessionID)
	if reason := l.Admission.ConsumeBudget(ctx, sessionID, runID); reason != "" {
		if pending.settlementContinuation {
			if reason == api.WakeReasonLookupFailed {
				l.Nudges.deferForReadRetry(ctx, sessionID, pending, fmt.Errorf("continuation budget lookup failed"))
				return false
			}
			settlementBlockedReason = reason
		}
		pending.ticket.Record(api.WakeStateDropped, reason, "", "")
		return false
	}
	l.Nudges.resetReadRetryAttempts(sessionID)
	loopLogRunPrompt(sessionID, wake)
	deps := l.loopDeps()
	if deps.RunPrompt != nil {
		promptCtx, err := l.Subscriptions.withWaitPreemption(ctx, sessionID, pending)
		if err != nil {
			pending.ticket.Record(api.WakeStateDropped, api.WakeReasonLookupFailed, "", "")
			return false
		}
		_, err = deps.RunPrompt(actionoutcome.WithTicket(promptCtx, pending.ticket), pending.actionableInput(sessionID))
		pending.ticket.RefuseBeforeAdmission(preAdmissionReason(err))
	} else {
		pending.ticket.Record(api.WakeStateDropped, api.WakeReasonDefect, "", "")
	}
	return true
}
func preAdmissionReason(err error) api.WakeReason {
	switch {
	case err == nil, errors.Is(err, context.Canceled):
		return api.WakeReasonTurnSettled
	case errors.Is(err, store.ErrSessionNotFound):
		return api.WakeReasonSessionMissing
	case errors.Is(err, lifecycle.ErrStopping):
		return api.WakeReasonUserStopped
	}
	if _, ok := noticeerr.CodeOf(err); ok {
		return api.WakeReasonPolicyDenied
	}
	return api.WakeReasonLookupFailed
}

func (l *HostTurns) releasePromptActiveAndRedrain(ctx context.Context, sessionID string) {
	l.promptActive.Delete(sessionID)
	l.Nudges.schedulePendingDrain(ctx, sessionID, true)
}
func (l *HostTurns) spawnAsyncTurn(ctx context.Context, sessionID string, fn func(ctx context.Context)) {
	finish, open := l.Nudges.lifetimes.enter(sessionID)
	if !open {
		return
	}
	defer finish()
	// Dispatch ownership is goroutine-local. A synchronous drain may reenter
	// the caller's lane, but a scheduled drain must acquire its own.
	if detach := l.loopDeps().DetachDispatch; detach != nil {
		ctx = detach(ctx)
	}
	timeout := l.Facts.sessionLimits(ctx, sessionID).CoordinatorHostTurnTimeout()
	ctx, cancel := context.WithTimeout(actionoutcome.IndependentWork(context.WithoutCancel(ctx)), timeout)
	work := l.registerAsyncTurn(sessionID, cancel)
	go func() {
		defer l.finishAsyncTurn(sessionID, work)
		defer observability.GuardPanic("coordinator.loopwake.async_turn")
		fn(ctx)
	}()
}
func (l *HostTurns) registerAsyncTurn(sessionID string, cancel context.CancelFunc) *asyncTurnWork {
	work := &asyncTurnWork{cancel: cancel, done: make(chan struct{})}
	l.asyncTurnsMu.Lock()
	l.asyncEpoch++
	if len(l.asyncTurnsBySession) == 0 {
		l.asyncDrained = make(chan struct{})
	}
	if l.asyncTurnsBySession == nil {
		l.asyncTurnsBySession = make(map[string]map[*asyncTurnWork]struct{})
	}
	if l.asyncTurnsBySession[sessionID] == nil {
		l.asyncTurnsBySession[sessionID] = make(map[*asyncTurnWork]struct{})
	}
	l.asyncTurnsBySession[sessionID][work] = struct{}{}
	l.asyncTurnsMu.Unlock()
	return work
}
func (l *HostTurns) finishAsyncTurn(sessionID string, work *asyncTurnWork) {
	if work == nil {
		return
	}
	l.asyncTurnsMu.Lock()
	delete(l.asyncTurnsBySession[sessionID], work)
	if len(l.asyncTurnsBySession[sessionID]) == 0 {
		delete(l.asyncTurnsBySession, sessionID)
	}
	work.cancel()
	close(work.done)
	if len(l.asyncTurnsBySession) == 0 {
		close(l.asyncDrained)
		l.asyncDrained = nil
	}
	l.asyncTurnsMu.Unlock()
}
func (l *HostTurns) cancelAndDrainAsyncTurns(sessionID string) {
	l.asyncTurnsMu.Lock()
	works := make([]*asyncTurnWork, 0, len(l.asyncTurnsBySession[sessionID]))
	for work := range l.asyncTurnsBySession[sessionID] {
		works = append(works, work)
		work.cancel()
	}
	l.asyncTurnsMu.Unlock()
	for _, work := range works {
		<-work.done
	}
}

// WaitForAsyncTurns waits for the registry's next idle transition. A later
// admission starts a separate interval, even while earlier waiters wake up.
func (l *HostTurns) WaitForAsyncTurns(ctx context.Context) {
	if l == nil {
		return
	}
	l.asyncTurnsMu.Lock()
	drained := l.asyncDrained
	l.asyncTurnsMu.Unlock()
	if drained == nil {
		return
	}
	select {
	case <-drained:
		return
	case <-ctx.Done():
	}
	l.asyncTurnsMu.Lock()
	if l.asyncDrained == drained {
		for _, set := range l.asyncTurnsBySession {
			for work := range set {
				work.cancel()
			}
		}
	}
	l.asyncTurnsMu.Unlock()
	<-drained
}

// Epoch increases each time an async coordinator turn is admitted.
func (l *HostTurns) Epoch() uint64 {
	if l == nil {
		return 0
	}
	l.asyncTurnsMu.Lock()
	defer l.asyncTurnsMu.Unlock()
	return l.asyncEpoch
}

// Busy reports whether any async coordinator turn is currently running.
func (l *HostTurns) Busy() bool {
	if l == nil {
		return false
	}
	l.asyncTurnsMu.Lock()
	defer l.asyncTurnsMu.Unlock()
	return len(l.asyncTurnsBySession) > 0
}
func (l *HostTurns) BeginUserTurnSettlement(ctx context.Context, sessionID string) (func(), bool) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return func() {}, false
	}
	if l.Admission.PromptExecutionActive(sessionID) || (!l.hostTurnBlocked(ctx, sessionID) && l.Nudges.HasPendingLoopWakes(sessionID)) {
		return func() {}, false
	}
	if _, loaded := l.promptActive.LoadOrStore(sessionID, struct{}{}); loaded {
		return func() {}, false
	}
	if l.Admission.PromptExecutionActive(sessionID) || (!l.hostTurnBlocked(ctx, sessionID) && l.Nudges.HasPendingLoopWakes(sessionID)) {
		l.releasePromptActiveAndRedrain(ctx, sessionID)
		return func() {}, false
	}
	return func() { l.releasePromptActiveAndRedrain(ctx, sessionID) }, true
}
func (l *HostTurns) Active(sessionID string) bool {
	_, active := l.promptActive.Load(sessionID)
	return active
}
func (l *HostTurns) hostTurnBlocked(ctx context.Context, sessionID string) bool {
	blocked := l.loopDeps().HostTurnBlocked
	return blocked != nil && blocked(ctx, sessionID)
}
func (l *HostTurns) hostTurnBlockedStatus(ctx context.Context, sessionID string) (bool, error) {
	deps := l.loopDeps()
	if deps.HostTurnBlockedStatus != nil {
		return deps.HostTurnBlockedStatus(ctx, sessionID)
	}
	if deps.HostTurnBlocked != nil {
		return deps.HostTurnBlocked(ctx, sessionID), nil
	}
	return false, nil
}

type asyncTurnWork struct {
	cancel context.CancelFunc
	done   chan struct{}
}
