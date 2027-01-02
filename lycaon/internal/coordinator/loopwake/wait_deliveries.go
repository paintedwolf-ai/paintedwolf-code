package loopwake

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

// RecoveredWaitFailure is a recovered wait on all workers whose worker state
// needs repair before anything can judge it.
type RecoveredWaitFailure struct {
	SessionID string
	ProjectID string
	LeaseID   string
	Condition awaitstore.Condition
	Err       error
}

// EndedWait is a wait's end that the session's next turn opens with.
type EndedWait struct {
	// MessageID is the wait's ID, so the chat itself shows that it has the
	// result.
	MessageID string
	Condition awaitstore.Condition
}

type WaitDeliveriesDeps struct {
	RunWaitResume          func(ctx context.Context, sessionID string, delivery WaitDelivery) (*promptresult.Result, error)
	OnRecoveredWaitFailure func(ctx context.Context, failure RecoveredWaitFailure) error
}

type WaitDeliveries struct {
	depsMu      sync.RWMutex
	deps        WaitDeliveriesDeps
	waitWinners sync.Map
	// endedWaits holds wait ends that no resume turn delivers, until the
	// session's next turn has stored them.
	endedMu    sync.Mutex
	endedWaits map[string][]EndedWait
	// tellings holds a *waitTelling for each parked program, by its wait's ID.
	tellings      sync.Map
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
		l.WaitTold(prior.LeaseID)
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

// dropWinner gives up a result that a later wait of the session has replaced.
func (l *WaitDeliveries) dropWinner(sessionID string, winner *waitWinner) {
	if l.waitWinners.CompareAndDelete(strings.TrimSpace(sessionID), winner) {
		l.WaitTold(winner.LeaseID)
	}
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
	if winner == nil || winner.waiting.Load() || l.Turns.hostTurnBlocked(ctx, sessionID) || !l.sameWaitWinner(sessionID, winner) {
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
	// Recheck winner identity, a held delivery, and host-turn block after acquiring promptActive.
	if winner.waiting.Load() || l.Turns.hostTurnBlocked(ctx, sessionID) || !l.sameWaitWinner(sessionID, winner) {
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
		l.holdResume(ctx, sessionID, winner, "wait resume runner unavailable")
		return
	}
	_, err := deps.RunWaitResume(actionoutcome.WithLease(ctx, winner.LeaseID, &winner.handoff), sessionID, WaitDelivery{
		LeaseID: winner.LeaseID, Condition: winner.Condition,
		Pending:  func() bool { return l.sameWaitWinner(sessionID, winner) },
		Admitted: func() error { return l.markWaitWinnerDelivered(ctx, sessionID, winner) },
	})
	if !l.sameWaitWinner(sessionID, winner) {
		redrain = true
		var unbegun *UnbegunTurnError
		if errors.As(err, &unbegun) && unbegun.ReceiptID != "" {
			l.Subscriptions.Nudges.holdWaitReceipt(ctx, sessionID, winner, unbegun)
			return
		}
		result := actionoutcome.WakeResult(api.WakeReasonTurnSettled)
		if err != nil {
			result = actionoutcome.WakeResult(api.WakeReasonLookupFailed)
		}
		winner.handoff.Resolve(result)
		l.WaitTold(winner.LeaseID)
		return
	}
	if !l.Turns.hostTurnBlocked(ctx, sessionID) {
		cause := "wait resume admission was not acknowledged"
		if err != nil {
			cause = err.Error()
		}
		l.holdResume(ctx, sessionID, winner, cause)
	}
}
func (l *WaitDeliveries) deliverUnknownWaitFailure(ctx context.Context, sessionID string, winner *waitWinner) {
	if l == nil || winner == nil {
		return
	}
	if !winner.surfaced.Load() {
		if err := l.surfaceRecoveredWaitFailure(ctx, RecoveredWaitFailure{
			SessionID: strings.TrimSpace(sessionID),
			ProjectID: winner.ProjectID,
			LeaseID:   winner.LeaseID,
			Condition: winner.Condition,
			Err: &workeroutcomes.ReadUnknownError{
				Kind:      workeroutcomes.ReadUnknownReadFailed,
				SessionID: strings.TrimSpace(sessionID),
				Detail:    winner.Condition.Report,
			},
		}); err != nil {
			l.holdResume(ctx, sessionID, winner, err.Error())
			return
		}
		winner.surfaced.Store(true)
	}
	if err := l.markWaitWinnerDelivered(ctx, sessionID, winner); err != nil {
		l.holdResume(ctx, sessionID, winner, err.Error())
		return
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
		l.rememberEndedWait(failure.SessionID, EndedWait{MessageID: failure.LeaseID, Condition: failure.Condition})
		return nil
	}
	l.rememberEndedWait(failure.SessionID, EndedWait{MessageID: failure.LeaseID, Condition: failure.Condition})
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

// holdResume keeps a wait's result that could not be delivered for the queue's
// next pass.
func (l *WaitDeliveries) holdResume(ctx context.Context, sessionID string, winner *waitWinner, cause string) {
	if winner == nil || !l.sameWaitWinner(sessionID, winner) || !winner.waiting.CompareAndSwap(false, true) {
		return
	}
	slog.WarnContext(ctx, "a wait's result is held until it can be delivered",
		"component", loopLogComponent, "session_id", sessionID, "lease_id", winner.LeaseID, "cause", cause)
}

// askAgain delivers every result that no turn has had.
func (l *WaitDeliveries) askAgain(ctx context.Context) {
	l.waitWinners.Range(func(key, value any) bool {
		value.(*waitWinner).waiting.Store(false)
		l.runWaitResumeAsync(context.WithoutCancel(ctx), key.(string))
		return true
	})
}

func (l *WaitDeliveries) rememberEndedWait(sessionID string, ended EndedWait) {
	sessionID = strings.TrimSpace(sessionID)
	if l == nil || sessionID == "" {
		return
	}
	l.endedMu.Lock()
	defer l.endedMu.Unlock()
	if l.endedWaits == nil {
		l.endedWaits = map[string][]EndedWait{}
	}
	l.endedWaits[sessionID] = append(l.endedWaits[sessionID], ended)
}

// DeliverEndedWaits hands the session's opening turn the wait ends it has not
// had, oldest first. Each stays held until show has stored its message.
func (l *WaitDeliveries) DeliverEndedWaits(ctx context.Context, sessionID string, show func(EndedWait) error) error {
	sessionID = strings.TrimSpace(sessionID)
	for {
		l.endedMu.Lock()
		held := l.endedWaits[sessionID]
		l.endedMu.Unlock()
		if len(held) == 0 {
			return nil
		}
		ended := held[0]
		presented, err := l.Subscriptions.WatchStore().PresentWait(ctx, sessionID, "", ended.Condition)
		if err != nil {
			return err
		}
		if err := show(EndedWait{MessageID: ended.MessageID, Condition: presented}); err != nil {
			return err
		}
		l.dropEndedWait(sessionID, ended.MessageID)
		l.WaitTold(ended.MessageID)
	}
}

func (l *WaitDeliveries) dropEndedWait(sessionID, messageID string) {
	l.endedMu.Lock()
	defer l.endedMu.Unlock()
	rest := slices.DeleteFunc(slices.Clone(l.endedWaits[sessionID]), func(ended EndedWait) bool { return ended.MessageID == messageID })
	if len(rest) == 0 {
		delete(l.endedWaits, sessionID)
		return
	}
	l.endedWaits[sessionID] = rest
}

func (l *WaitDeliveries) forgetEndedWaits(sessionID string) {
	l.endedMu.Lock()
	delete(l.endedWaits, strings.TrimSpace(sessionID))
	l.endedMu.Unlock()
}
