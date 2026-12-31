package loopwake

import (
	"context"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/pkg/api"
)

func (l *LoopEngine) ForgetSession(ctx context.Context, sessionID string) {
	l.releaseSession(ctx, sessionID, false)
}

func (l *LoopEngine) StopSession(ctx context.Context, sessionID string) {
	l.releaseSession(ctx, sessionID, true)
}

func (l *LoopEngine) releaseSession(ctx context.Context, sessionID string, stopped bool) {
	if l == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	finish, owner := l.Nudges.lifetimes.retire(sessionID)
	if !owner {
		return
	}
	defer finish()
	if _, err := l.Subscriptions.interruptParkedProgram(ctx, sessionID, false); err != nil {
		slog.WarnContext(ctx, "parked program interrupt failed during session release", "session_id", sessionID, "error", err)
		l.Subscriptions.parkedPrograms.Delete(sessionID)
	}
	cause := "session deletion"
	if stopped {
		cause = "session stop"
	}
	l.Subscriptions.interruptUnownedLeases(ctx, sessionID, "canceled", cause)
	l.Deliveries.closeWinner(ctx, sessionID, api.WakeReasonSessionClosed)
	l.Turns.cancelAndDrainAsyncTurns(sessionID)
	l.Waits.ForgetSession(ctx, sessionID)
	l.Nudges.ForgetSession(sessionID)
	l.Turns.ForgetSession(sessionID)
	l.Admission.ForgetSession(sessionID)
	l.Observations.ForgetSession(sessionID)
	l.Deliveries.closeWinner(ctx, sessionID, api.WakeReasonSessionClosed)
	l.Deliveries.TakeEndedWaits(ctx, sessionID)
	if stopped {
		l.Outcomes.Stop(sessionID)
	} else {
		l.Outcomes.Forget(sessionID)
	}
}
func (l *WaitSubscriptions) InterruptSession(ctx context.Context, sessionID string) {
	l.interruptUnownedLeases(ctx, sessionID, "canceled", "session closed")
}
func (l *WaitDeliveries) closeWinner(ctx context.Context, sessionID string, reason api.WakeReason) {
	trimmed := strings.TrimSpace(sessionID)
	l.deliveryMu.Lock()
	retiredEntry, retiredWakes := l.retireBatchResumeLocked(trimmed)
	value, ok := l.waitWinners.LoadAndDelete(trimmed)
	l.deliveryMu.Unlock()
	routeBatchWakes(retiredEntry, retiredWakes)
	if ok {
		winner := value.(*waitWinner)
		winner.handoff.Resolve(actionoutcome.WakeResult(reason))
		l.publishDeliveryActivity(context.WithoutCancel(ctx), winner.activity)
	}
}
func (l *HostTurns) ForgetSession(sessionID string) { l.promptActive.Delete(sessionID) }
func (l *PromptObservations) ForgetSession(sessionID string) {
	l.promptWorkflow.Delete(sessionID)
}
func (l *Admission) ForgetSession(sessionID string) {
	l.promptExecution.Delete(sessionID)
	l.budget.Range(func(key, _ any) bool {
		if k, ok := key.(loopBudgetKey); ok && k.sessionID == sessionID {
			l.budget.Delete(key)
		}
		return true
	})
}
func (l *Nudges) ForgetSession(sessionID string) {
	l.ClearPending(sessionID, api.WakeReasonSessionClosed)
	l.pendingDrain.Delete(sessionID)
}
func (l *Waits) ForgetSession(ctx context.Context, sessionID string) {
	if cr := l.cacheRefreshManager(); cr != nil {
		cr.CancelSession(strings.TrimSpace(sessionID))
	}
	for {
		value, ok := l.sleep.LoadAndDelete(sessionID)
		if !ok {
			break
		}
		if st, valid := value.(*sessionSleep); valid && st != nil {
			st.mu.Lock()
			timerDone := st.timerDone
			cancelSleepTimerLocked(st)
			st.waitTriggers = nil
			st.conditions = nil
			st.processHandles = nil
			st.workerHandles = nil
			st.refusalHandles = nil
			closed, hadLease := closeWaitLeaseLocked(st, sessionID)
			st.mu.Unlock()
			if hadLease {
				l.publishWaitLease(ctx, closed)
			}
			if timerDone != nil {
				<-timerDone
			}
		}
	}
}
