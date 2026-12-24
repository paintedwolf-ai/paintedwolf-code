package loopwake

import (
	"context"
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
	// retired is why every open wait of the session is over; no winner ends it.
	retired string
	// recovered marks a wait found armed after a restart. If its chat already
	// has the result, only the record was missing.
	recovered bool
	// settled follows the store's answer.
	settled func(ctx context.Context, lease awaitstore.Lease, won bool)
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

// answeredEnding is an ending the store has answered.
type answeredEnding struct {
	*waitEnding
	lease awaitstore.Lease
	won   bool
}

func settleAnswered(ctx context.Context, answered []answeredEnding) {
	for _, a := range answered {
		if a.settled != nil {
			a.settled(ctx, a.lease, a.won)
		}
	}
}

// RecordEndings records the endings the store has not taken yet.
func (l *WaitSubscriptions) RecordEndings(ctx context.Context) {
	// Whoever holds the lock is writing; the next pass asks again.
	if !l.endings.mu.TryLock() {
		return
	}
	answered := l.recordHeldLocked(ctx)
	l.endings.mu.Unlock()
	settleAnswered(ctx, answered)
}

// end holds an ending and asks the store to take it. It reports whether this
// ending is how the wait ends, recorded or still held.
func (l *WaitSubscriptions) end(ctx context.Context, ending *waitEnding) bool {
	l.endings.mu.Lock()
	if ending.retired != "" {
		l.endings.dropUnnamedLocked(ending.lease.SessionID)
	}
	l.endings.held = append(l.endings.held, ending)
	answered := l.recordHeldLocked(ctx)
	l.endings.mu.Unlock()
	settleAnswered(ctx, answered)
	for _, a := range answered {
		if a.waitEnding == ending {
			return a.won
		}
	}
	return true
}

// recordHeldLocked asks the store for every held ending and keeps those it
// cannot answer, with the later ones of the same session behind them.
func (l *WaitSubscriptions) recordHeldLocked(ctx context.Context) []answeredEnding {
	var answered []answeredEnding
	var kept []*waitEnding
	refused := map[string]bool{}
	for _, ending := range l.endings.held {
		sessionID := ending.lease.SessionID
		if refused[sessionID] {
			kept = append(kept, ending)
			continue
		}
		lease, won, err := l.recordEnding(ctx, ending)
		if err != nil {
			slog.WarnContext(ctx, "a wait's end is not recorded yet", "component", loopLogComponent,
				"session_id", sessionID, "lease_id", ending.lease.ID, "error", err)
			refused[sessionID] = true
			kept = append(kept, ending)
			continue
		}
		answered = append(answered, answeredEnding{waitEnding: ending, lease: lease, won: won})
	}
	l.endings.held = kept
	return answered
}

func (l *WaitSubscriptions) recordEnding(ctx context.Context, ending *waitEnding) (awaitstore.Lease, bool, error) {
	store, lease := l.durableWaitStore(), ending.lease
	if store == nil {
		return lease, false, nil
	}
	if ending.retired != "" {
		return lease, false, store.RetireSession(ctx, lease.SessionID, ending.status, ending.retired)
	}
	if lease.ID == "" {
		active, armed, err := store.ForSession(ctx, lease.SessionID)
		if err != nil || !armed {
			return lease, false, err
		}
		lease = active
	}
	if ending.recovered {
		delivered, err := l.chatHasWait(ctx, lease)
		if err != nil {
			return lease, false, err
		}
		if delivered {
			ending.status = "interrupted"
		}
	}
	won, err := store.SettleLease(ctx, lease.ID, ending.status, ending.winner)
	return lease, won, err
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
		event := parkedEvent{ctx: stopCtx, resume: true}
		if _, decided := parked.claim(event); !decided {
			finish()
			continue
		}
		go func() {
			defer finish()
			defer observability.GuardPanic("coordinator.loopwake.stop_command")
			parked.finish(event)
		}()
	}
}

// Resumed clears what the loop still held for sessions whose waits are over.
func (l *WaitSubscriptions) Resumed(ctx context.Context, sessionIDs []string) {
	for _, sessionID := range sessionIDs {
		l.Waits.breakSleep(ctx, sessionID, "wait over", true)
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
