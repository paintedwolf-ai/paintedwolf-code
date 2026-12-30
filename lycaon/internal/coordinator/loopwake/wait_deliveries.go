package loopwake

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

// RecoveredWaitFailure describes a recoverable host failure surfaced when a
// recovered whole-set wait exhausts bounded rechecks without a known reading.
type RecoveredWaitFailure struct {
	SessionID string
	ProjectID string
	LeaseID   string
	Condition awaitstore.Condition
	Err       error
}

type WaitDeliveriesDeps struct {
	RunWaitResume          func(ctx context.Context, sessionID string, delivery WaitDelivery) (*promptresult.Result, error)
	OnRecoveredWaitFailure func(ctx context.Context, failure RecoveredWaitFailure) error
}

type queuedEndedWait struct {
	token uint64
	cond  awaitstore.Condition
}

type WaitDeliveries struct {
	depsMu      sync.RWMutex
	deps        WaitDeliveriesDeps
	waitWinners sync.Map
	// endedWaits holds wait ends that no resume turn delivers; the session's
	// next turn opens with them.
	endedMu       sync.Mutex
	endedSeq      uint64
	endedWaits    map[string][]queuedEndedWait
	Admission     *Admission
	Turns         *HostTurns
	Subscriptions *WaitSubscriptions
}

func (l *WaitDeliveries) setDeps(deps WaitDeliveriesDeps) {
	l.depsMu.Lock()
	l.deps = deps
	l.depsMu.Unlock()
}
func (l *WaitDeliveries) loopDeps() WaitDeliveriesDeps {
	if l == nil {
		return WaitDeliveriesDeps{}
	}
	l.depsMu.RLock()
	defer l.depsMu.RUnlock()
	return l.deps
}
func (l *WaitDeliveries) rememberWaitWinner(ctx context.Context, sessionID, projectID, leaseID string, winner awaitstore.Condition) {
	l.rememberWaitDelivery(context.WithoutCancel(ctx), sessionID, projectID, leaseID, winner, WaitLease{})
}

func (l *WaitDeliveries) rememberWaitDelivery(ctx context.Context, sessionID, projectID, leaseID string, winner awaitstore.Condition, activity WaitLease) *waitWinner {
	if l == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(winner.Kind) == "" {
		return nil
	}
	entry := &waitWinner{
		LeaseID:   strings.TrimSpace(leaseID),
		ProjectID: strings.TrimSpace(projectID),
		Condition: winner,
		activity:  activity,
	}
	if old, loaded := l.waitWinners.Swap(sessionID, entry); loaded {
		prior := old.(*waitWinner)
		prior.handoff.Resolve(actionoutcome.WakeResult(api.WakeReasonTurnSettled))
		l.publishDeliveryActivity(ctx, prior.activity)
	}
	return entry
}

func (l *WaitDeliveries) publishDeliveryActivity(ctx context.Context, activity WaitLease) {
	if activity.ActivityID != "" && l.Subscriptions != nil {
		l.Subscriptions.Waits.publishWaitLease(ctx, activity)
	}
}

func (l *WaitDeliveries) waitWinner(sessionID string) (*waitWinner, bool) {
	if l == nil {
		return nil, false
	}
	winner, ok := l.waitWinners.Load(strings.TrimSpace(sessionID))
	result, valid := winner.(*waitWinner)
	return result, ok && valid
}
func (l *WaitDeliveries) markWaitWinnerDelivered(ctx context.Context, sessionID string, winner *waitWinner) error {
	if winner == nil {
		return nil
	}
	if store := l.Subscriptions.durableWaitStore(); store != nil && winner.LeaseID != "" {
		if err := store.MarkResumeDelivered(ctx, winner.LeaseID); err != nil {
			return err
		}
	}
	if l.waitWinners.CompareAndDelete(strings.TrimSpace(sessionID), winner) {
		l.publishDeliveryActivity(ctx, winner.activity)
	}
	return nil
}
func (l *WaitDeliveries) runWaitResumeAsync(ctx context.Context, sessionID string) {
	if l.Admission.PromptExecutionActive(sessionID) || l.Turns.hostTurnBlocked(ctx, sessionID) {
		return
	}
	if l.Turns.Active(sessionID) {
		return
	}
	l.Turns.spawnAsyncTurn(ctx, sessionID, func(ctx context.Context) {
		winner, ok := l.waitWinner(sessionID)
		if !ok {
			return
		}
		l.runWaitResume(ctx, sessionID, winner)
	})
}
func (l *WaitDeliveries) runWaitResume(ctx context.Context, sessionID string, winner *waitWinner) {
	if winner == nil || winner.retryScheduled.Load() || l.Turns.hostTurnBlocked(ctx, sessionID) || !l.sameWaitWinner(sessionID, winner) {
		return
	}
	if _, loaded := l.Turns.promptActive.LoadOrStore(sessionID, struct{}{}); loaded {
		return
	}
	redrain := false
	defer func() {
		if redrain {
			l.Turns.releasePromptActiveAndRedrain(ctx, sessionID)
		} else {
			l.Turns.promptActive.Delete(sessionID)
		}
	}()
	// Recheck winner identity, retry backoff, and host-turn block after acquiring promptActive.
	if winner.retryScheduled.Load() || l.Turns.hostTurnBlocked(ctx, sessionID) || !l.sameWaitWinner(sessionID, winner) {
		redrain = !l.sameWaitWinner(sessionID, winner)
		return
	}
	if !winner.deliveryActive.CompareAndSwap(false, true) {
		return
	}
	defer winner.deliveryActive.Store(false)
	if winner.Condition.Outcome == awaitstore.Outcome(workeroutcomes.WaitInterruptUnknown) {
		l.deliverUnknownWaitFailure(ctx, sessionID, winner)
		return
	}
	deps := l.loopDeps()
	if deps.RunWaitResume == nil {
		l.scheduleWaitResumeRetry(ctx, sessionID, winner, "wait resume runner unavailable")
		return
	}
	_, err := deps.RunWaitResume(actionoutcome.WithLease(ctx, winner.LeaseID, &winner.handoff), sessionID, WaitDelivery{
		LeaseID: winner.LeaseID, Condition: winner.Condition,
		Pending:  func() bool { return l.sameWaitWinner(sessionID, winner) },
		Admitted: func() error { return l.markWaitWinnerDelivered(ctx, sessionID, winner) },
	})
	if !l.sameWaitWinner(sessionID, winner) {
		result := actionoutcome.WakeResult(api.WakeReasonTurnSettled)
		if err != nil {
			result = actionoutcome.WakeResult(api.WakeReasonLookupFailed)
		}
		winner.handoff.Resolve(result)
		redrain = true
		return
	}
	if !l.Turns.hostTurnBlocked(ctx, sessionID) {
		cause := "wait resume admission was not acknowledged"
		if err != nil {
			cause = err.Error()
		}
		l.scheduleWaitResumeRetry(ctx, sessionID, winner, cause)
	}
}
func (l *WaitDeliveries) deliverUnknownWaitFailure(ctx context.Context, sessionID string, winner *waitWinner) {
	if l == nil || winner == nil {
		return
	}
	err := l.surfaceRecoveredWaitFailure(ctx, RecoveredWaitFailure{
		SessionID: strings.TrimSpace(sessionID),
		ProjectID: winner.ProjectID,
		LeaseID:   winner.LeaseID,
		Condition: winner.Condition,
		Err: &workeroutcomes.ReadUnknownError{
			Kind:      workeroutcomes.ReadUnknownReadFailed,
			SessionID: strings.TrimSpace(sessionID),
			Detail:    winner.Condition.Report,
		},
	})
	if err != nil {
		// Leave the durable resume undelivered for later recovery, but clear the
		// in-memory winner so nudges do not spin in an unbounded retry loop.
		slog.ErrorContext(ctx, "surface unknown wait failure failed; preserving durable resume",
			"session_id", sessionID, "project_id", winner.ProjectID, "lease_id", winner.LeaseID, "error", err)
		if l.waitWinners.CompareAndDelete(strings.TrimSpace(sessionID), winner) {
			l.publishDeliveryActivity(ctx, winner.activity)
		}
		winner.handoff.Resolve(actionoutcome.WakeResult(api.WakeReasonLookupFailed))
		return
	}
	if err := l.markWaitWinnerDelivered(ctx, sessionID, winner); err != nil {
		slog.WarnContext(ctx, "mark unknown wait winner delivered failed",
			"session_id", sessionID, "lease_id", winner.LeaseID, "error", err)
		if l.waitWinners.CompareAndDelete(strings.TrimSpace(sessionID), winner) {
			l.publishDeliveryActivity(ctx, winner.activity)
		}
	}
	winner.handoff.Resolve(actionoutcome.WakeResult(api.WakeReasonLookupFailed))
}

func (l *WaitDeliveries) surfaceRecoveredWaitFailure(ctx context.Context, failure RecoveredWaitFailure) error {
	if l == nil {
		return nil
	}
	if hook := l.loopDeps().OnRecoveredWaitFailure; hook != nil {
		if err := hook(ctx, failure); err != nil {
			slog.ErrorContext(ctx, "recovered whole-set wait failure hook failed",
				"component", "coordinator_loop",
				"session_id", failure.SessionID,
				"project_id", failure.ProjectID,
				"lease_id", failure.LeaseID,
				"code", failure.Condition.Code,
				"error", err)
			return err
		}
		l.rememberEndedWait(failure.SessionID, failure.Condition)
		return nil
	}
	l.rememberEndedWait(failure.SessionID, failure.Condition)
	slog.ErrorContext(ctx, "recovered whole-set wait surfaced host failure",
		"component", "coordinator_loop",
		"session_id", failure.SessionID,
		"project_id", failure.ProjectID,
		"lease_id", failure.LeaseID,
		"code", failure.Condition.Code,
		"error", failure.Err)
	return nil
}

func (l *WaitDeliveries) sameWaitWinner(sessionID string, winner *waitWinner) bool {
	current, ok := l.waitWinner(sessionID)
	return ok && current == winner
}
func (l *WaitDeliveries) scheduleWaitResumeRetry(ctx context.Context, sessionID string, winner *waitWinner, cause string) {
	if winner == nil || !l.sameWaitWinner(sessionID, winner) || !winner.retryScheduled.CompareAndSwap(false, true) {
		return
	}
	attempt := winner.retryAttempt.Add(1)
	delay := waitResumeRetryDelay(attempt)
	slog.WarnContext(ctx, "wait resume delivery deferred", "session_id", sessionID, "lease_id", winner.LeaseID,
		"retry_attempt", attempt, "retry_in", delay, "cause", cause)
	l.Turns.spawnAsyncTurn(ctx, sessionID, func(ctx context.Context) {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			winner.retryScheduled.Store(false)
			return
		case <-timer.C:
		}
		winner.retryScheduled.Store(false)
		l.runWaitResume(ctx, sessionID, winner)
	})
}

func (l *WaitDeliveries) rememberEndedWait(sessionID string, winner awaitstore.Condition) {
	sessionID = strings.TrimSpace(sessionID)
	if l == nil || sessionID == "" {
		return
	}
	l.endedMu.Lock()
	defer l.endedMu.Unlock()
	if l.endedWaits == nil {
		l.endedWaits = map[string][]queuedEndedWait{}
	}
	l.endedSeq++
	l.endedWaits[sessionID] = append(l.endedWaits[sessionID], queuedEndedWait{token: l.endedSeq, cond: winner})
}

// DeliverEndedWaits presents each ended wait for sessionID oldest first, passes
// it to deliver, and removes it from memory only after deliver succeeds.
func (l *WaitDeliveries) DeliverEndedWaits(ctx context.Context, sessionID string, deliver func(ctx context.Context, ended awaitstore.Condition) error) error {
	if l == nil || deliver == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	for {
		l.endedMu.Lock()
		queue := l.endedWaits[sessionID]
		if len(queue) == 0 {
			l.endedMu.Unlock()
			return nil
		}
		entry := queue[0]
		l.endedMu.Unlock()

		presented := entry.cond
		if l.Subscriptions != nil && l.Subscriptions.WatchStore() != nil {
			if p, err := l.Subscriptions.WatchStore().PresentWait(ctx, sessionID, "", entry.cond); err == nil {
				presented = p
			} else {
				presented.Report = ""
			}
		}

		if err := deliver(ctx, presented); err != nil {
			return err
		}

		l.endedMu.Lock()
		cur := l.endedWaits[sessionID]
		if len(cur) > 0 && cur[0].token == entry.token {
			cur = cur[1:]
			if len(cur) == 0 {
				delete(l.endedWaits, sessionID)
			} else {
				l.endedWaits[sessionID] = cur
			}
		}
		l.endedMu.Unlock()
	}
}

// DeliverEndedWaitTexts presents each ended wait for sessionID oldest first,
// formats it as a loop-wake message, passes it to deliver, and removes it only
// after deliver succeeds.
func (l *WaitDeliveries) DeliverEndedWaitTexts(ctx context.Context, sessionID string, deliver func(ctx context.Context, text string) error) error {
	if deliver == nil {
		return nil
	}
	return l.DeliverEndedWaits(ctx, sessionID, func(ctx context.Context, ended awaitstore.Condition) error {
		return deliver(ctx, WaitEndedText(ended))
	})
}

// TakeEndedWaits returns, once, the wait ends the session's next turn opens
// with, oldest first.
func (l *WaitDeliveries) TakeEndedWaits(ctx context.Context, sessionID string) []awaitstore.Condition {
	if l == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	l.endedMu.Lock()
	queued := l.endedWaits[sessionID]
	delete(l.endedWaits, sessionID)
	l.endedMu.Unlock()
	if len(queued) == 0 {
		return nil
	}
	ended := make([]awaitstore.Condition, len(queued))
	for i, entry := range queued {
		winner := entry.cond
		if l.Subscriptions != nil && l.Subscriptions.WatchStore() != nil {
			presented, err := l.Subscriptions.WatchStore().PresentWait(ctx, sessionID, "", winner)
			if err != nil {
				winner.Report = ""
				ended[i] = winner
				continue
			}
			ended[i] = presented
			continue
		}
		ended[i] = winner
	}
	return ended
}
