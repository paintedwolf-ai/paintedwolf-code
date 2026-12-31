package loopwake

import (
	"context"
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
	l.Subscriptions.interruptParkedProgram(ctx, sessionID, false)
	cause := "session deletion"
	if stopped {
		cause = "session stop"
	}
	l.Subscriptions.retireWaits(ctx, sessionID, "canceled", cause)
	l.Deliveries.closeWinner(ctx, sessionID, api.WakeReasonSessionClosed)
	l.Turns.cancelAndDrainAsyncTurns(sessionID)
	l.Waits.ForgetSession(ctx, sessionID)
	l.Nudges.ForgetSession(sessionID)
	l.Turns.ForgetSession(sessionID)
	l.Admission.ForgetSession(sessionID)
	l.Observations.ForgetSession(sessionID)
	l.Deliveries.closeWinner(ctx, sessionID, api.WakeReasonSessionClosed)
	l.Deliveries.forgetEndedWaits(sessionID)
	if stopped {
		l.Outcomes.Stop(sessionID)
	} else {
		l.Outcomes.Forget(sessionID)
	}
}

// closeWinner drops the result that no turn of the session has had, and returns it.
func (l *WaitDeliveries) closeWinner(ctx context.Context, sessionID string, reason api.WakeReason) *waitWinner {
	trimmed := strings.TrimSpace(sessionID)
	l.deliveryMu.Lock()
	retiredEntry, retiredWakes := l.retireBatchResumeLocked(trimmed)
	value, ok := l.waitWinners.LoadAndDelete(trimmed)
	l.deliveryMu.Unlock()
	routeBatchWakes(retiredEntry, retiredWakes)
	if !ok {
		return nil
	}
	winner := value.(*waitWinner)
	winner.handoff.Resolve(actionoutcome.WakeResult(reason))
	l.publishDeliveryActivity(context.WithoutCancel(ctx), winner.activity)
	return winner
}

// stopWinner closes a result for a stop. Nothing else holds what a command
// ended with, so that stays for the session's next turn.
func (l *WaitDeliveries) stopWinner(ctx context.Context, sessionID string, reason api.WakeReason) {
	winner := l.closeWinner(ctx, sessionID, reason)
	if winner == nil {
		return
	}
	switch WaitTrigger(winner.Condition.Kind) {
	case WaitTriggerProcessDone, WaitTriggerProgramDone:
		l.rememberEndedWait(sessionID, EndedWait{MessageID: winner.LeaseID, Condition: winner.Condition})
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
