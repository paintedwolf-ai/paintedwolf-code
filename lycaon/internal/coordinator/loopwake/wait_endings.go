package loopwake

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/observability"
)

// waitEnding is how a wait ended. It is held until the store has answered:
// recorded, or no longer armed. A store that cannot answer decides nothing.
type waitEnding struct {
	// lease names the wait. Without an ID the ending is for whatever its
	// session waits on, and holds until the session arms its next wait.
	lease  awaitstore.Lease
	status string
	winner awaitstore.Condition
	// find, if set, picks the wait such an ending is for among those armed.
	find func(ctx context.Context) (lease awaitstore.Lease, armed bool, err error)
	// read, if set, reads the winner; until then winner says that it is not known.
	read func(ctx context.Context) (awaitstore.Condition, error)
	// unread holds once read has failed. The next pass reads once more and then
	// ends the wait with the winner it has.
	unread bool
	// guard refuses the ending once the session's workers have moved on from
	// the state it was read from.
	guard *awaitstore.ParentGenerationGuard
	// retired is why every open wait of the session is over; no winner ends it.
	retired string
	// recovered marks a wait found armed after a restart. If its chat already
	// has the result, only the record was missing.
	recovered bool
	// settled follows the store's answer.
	settled func(ctx context.Context, answer waitAnswer)
}

// waitAnswer is what the store said to an ending.
type waitAnswer struct {
	lease awaitstore.Lease
	// won holds if this ending is how the wait ends.
	won bool
	// stale holds if the guard refused it, so the wait is still open.
	stale bool
	// late holds if the answer came in a later pass than the event.
	late bool
}

// waitEndings holds the endings the store has not answered yet, oldest first.
// The queue's pass asks for them; the event that ended a wait only asks sooner.
type waitEndings struct {
	// mu also orders the endings with the arming of a session's next wait.
	mu   sync.Mutex
	held []*waitEnding
}

// arm runs a session's arming of a wait, which ends the earlier ones in the
// store. What was held for whatever the session waited on is then answered.
func (e *waitEndings) arm(sessionID string, arm func() (armed bool, err error)) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	armed, err := arm()
	if err == nil && armed {
		e.dropUnnamedLocked(sessionID)
	}
	return err
}

func (e *waitEndings) dropUnnamedLocked(sessionID string) {
	e.held = slices.DeleteFunc(e.held, func(ending *waitEnding) bool {
		return ending.lease.SessionID == sessionID && ending.lease.ID == ""
	})
}

// takeOver makes a held ending an interruption: a turn that takes over delivers
// it, so nothing resumes on it. It reports false once the store has answered.
func (e *waitEndings) takeOver(leaseID string) (awaitstore.Condition, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, ending := range e.held {
		if ending.lease.ID == leaseID && ending.status == "resolved" {
			ending.status = "interrupted"
			return ending.winner, true
		}
	}
	return awaitstore.Condition{}, false
}

// overtaken reports whether a turn has gone on without this wait, which the
// store has not taken yet. The wait then no longer holds the session.
func (e *waitEndings) overtaken(lease awaitstore.Lease) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.overtakenLocked(lease)
}

func (e *waitEndings) overtakenLocked(lease awaitstore.Lease) bool {
	return slices.ContainsFunc(e.held, func(ending *waitEnding) bool {
		return ending.lease.SessionID == lease.SessionID && (ending.lease.ID == lease.ID || ending.lease.ID == "") &&
			(ending.status == "interrupted" || ending.status == "canceled")
	})
}

// sessionWait is the wait that holds a session: armed, and no turn has gone on
// without it.
func (l *WaitSubscriptions) sessionWait(ctx context.Context, sessionID string) (awaitstore.Lease, bool, error) {
	lease, armed, err := l.durableWaitStore().ForSession(ctx, sessionID)
	if err != nil || !armed || l.endings.overtaken(lease) {
		return awaitstore.Lease{}, false, err
	}
	return lease, true, nil
}

// endFor ends a wait for an event whose holder asks again after an error, so
// the ending is not held here as well.
func (l *WaitSubscriptions) endFor(ctx context.Context, lease awaitstore.Lease, winner awaitstore.Condition) (won bool, err error) {
	l.endings.mu.Lock()
	defer l.endings.mu.Unlock()
	if l.endings.overtakenLocked(lease) {
		return false, nil
	}
	return l.durableWaitStore().SettleLease(ctx, lease.ID, "resolved", winner)
}

// answeredEnding is an ending the store has answered.
type answeredEnding struct {
	*waitEnding
	answer waitAnswer
}

// settleAnswered lets each answered ending go on. All but the one that was
// just raised were held since an earlier pass.
func settleAnswered(ctx context.Context, answered []answeredEnding, raised *waitEnding) {
	for _, a := range answered {
		if a.settled != nil {
			a.answer.late = a.waitEnding != raised
			a.settled(ctx, a.answer)
		}
	}
}

// recordEndings records the endings the store has not taken yet.
func (l *WaitSubscriptions) recordEndings(ctx context.Context) {
	// Whoever holds the lock is writing; the next pass asks again.
	if !l.endings.mu.TryLock() {
		return
	}
	answered := l.recordHeldLocked(ctx, true)
	l.endings.mu.Unlock()
	settleAnswered(ctx, answered, nil)
}

// end holds an ending and asks the store to take it. It returns the store's
// answer, or held while there is none.
func (l *WaitSubscriptions) end(ctx context.Context, ending *waitEnding) (answer waitAnswer, held bool) {
	l.endings.mu.Lock()
	if ending.retired != "" {
		l.endings.dropUnnamedLocked(ending.lease.SessionID)
	}
	l.endings.held = append(l.endings.held, ending)
	answered := l.recordHeldLocked(ctx, false)
	l.endings.mu.Unlock()
	settleAnswered(ctx, answered, ending)
	for _, a := range answered {
		if a.waitEnding == ending {
			return a.answer, false
		}
	}
	return waitAnswer{lease: ending.lease}, true
}

// recordHeldLocked asks the store for every held ending and keeps those it
// cannot answer, with the later ones of the same session behind them.
func (l *WaitSubscriptions) recordHeldLocked(ctx context.Context, pass bool) []answeredEnding {
	var answered []answeredEnding
	var kept []*waitEnding
	refused := map[string]bool{}
	for _, ending := range l.endings.held {
		sessionID := ending.lease.SessionID
		if refused[sessionID] {
			kept = append(kept, ending)
			continue
		}
		answer, err := l.recordEnding(ctx, ending, pass)
		if err != nil {
			slog.WarnContext(ctx, "a wait's end is not recorded yet", "component", loopLogComponent,
				"session_id", sessionID, "lease_id", ending.lease.ID, "error", err)
			refused[sessionID] = true
			kept = append(kept, ending)
			continue
		}
		answered = append(answered, answeredEnding{waitEnding: ending, answer: answer})
	}
	l.endings.held = kept
	return answered
}

func (l *WaitSubscriptions) recordEnding(ctx context.Context, ending *waitEnding, pass bool) (waitAnswer, error) {
	store, lease := l.durableWaitStore(), ending.lease
	if store == nil {
		return waitAnswer{lease: lease}, nil
	}
	if ending.retired != "" {
		return waitAnswer{lease: lease}, store.RetireSession(ctx, lease.SessionID, ending.status, ending.retired)
	}
	if lease.ID == "" {
		find := ending.find
		if find == nil {
			find = func(ctx context.Context) (awaitstore.Lease, bool, error) {
				return store.ForSession(ctx, lease.SessionID)
			}
		}
		active, armed, err := find(ctx)
		if err != nil || !armed {
			return waitAnswer{lease: lease}, err
		}
		lease = active
	}
	if ending.recovered {
		delivered, err := l.chatHasWait(ctx, lease)
		if err != nil {
			return waitAnswer{lease: lease}, err
		}
		if delivered {
			ending.status = "interrupted"
		}
	}
	if ending.read != nil {
		winner, err := ending.read(ctx)
		switch {
		case err == nil:
			ending.winner, ending.read = winner, nil
		case !pass || !ending.unread:
			ending.unread = true
			return waitAnswer{lease: lease}, err
		default:
			slog.ErrorContext(ctx, "a wait ends without its result, which cannot be read", "component", loopLogComponent,
				"session_id", lease.SessionID, "lease_id", lease.ID, "error", err)
		}
	}
	var won bool
	var err error
	if ending.guard != nil {
		won, err = store.SettleLeaseIfGeneration(ctx, lease.ID, ending.status, ending.winner, *ending.guard)
		if errors.Is(err, awaitstore.ErrGenerationMismatch) {
			return waitAnswer{lease: lease, stale: true}, nil
		}
	} else {
		won, err = store.SettleLease(ctx, lease.ID, ending.status, ending.winner)
	}
	return waitAnswer{lease: lease, won: won}, err
}

// chatHasWait reports whether a chat already holds the message that delivers a
// wait, which bears the wait's ID. A worker's round takes its results from the
// queue instead.
func (l *WaitSubscriptions) chatHasWait(ctx context.Context, lease awaitstore.Lease) (bool, error) {
	has := l.loopDeps().HasMessage
	if has == nil || strings.TrimSpace(lease.WorkerJobID) != "" {
		return false, nil
	}
	return has(ctx, lease.SessionID, lease.ID)
}

// StopCommands begins to stop the commands these sessions wait for, joined by
// the engine's close. A command that is ending already is left to it.
func (l *WaitSubscriptions) StopCommands(ctx context.Context, sessionIDs []string) {
	for _, sessionID := range sessionIDs {
		value, live := l.parkedPrograms.Load(strings.TrimSpace(sessionID))
		if !live {
			// The recovery ends the wait of a command the host lost.
			continue
		}
		stopCtx, finish, err := l.Waits.timerWork.Begin(context.WithoutCancel(ctx))
		if err != nil {
			return
		}
		parked := value.(*parkedProgram)
		event := parkedEvent{resume: true}
		if _, decided := parked.claim(event); !decided {
			finish()
			continue
		}
		go func() {
			defer finish()
			defer observability.GuardPanic("coordinator.loopwake.stop_command")
			parked.finish(stopCtx, event)
		}()
	}
}

// Resumed clears what the loop still held for sessions whose waits are over.
func (l *WaitSubscriptions) Resumed(ctx context.Context, sessionIDs []string) {
	for _, sessionID := range sessionIDs {
		l.Waits.BreakSleep(ctx, sessionID, "wait over", true)
	}
}

// retireWaits ends what a session waits on because the session went on or
// closed. A parked command's wait ends with the command instead.
func (l *WaitSubscriptions) retireWaits(ctx context.Context, sessionID, status, cause string) {
	sessionID = strings.TrimSpace(sessionID)
	if _, parked := l.parkedPrograms.Load(sessionID); parked {
		return
	}
	l.end(ctx, &waitEnding{lease: awaitstore.Lease{SessionID: sessionID}, status: status, retired: cause})
}
