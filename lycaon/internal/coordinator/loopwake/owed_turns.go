package loopwake

import (
	"context"
	"log/slog"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
)

// OwedResult is a finished result the session has not been shown, as it stands
// now.
type OwedResult struct {
	Wake anchor.ID
	// Subject is the scan or worker job that finished, or the subscription that
	// fired.
	Subject string
	Env     anchor.Envelope
	// EndsWait lets the result end a wait on its kind of work.
	EndsWait bool
	// StartsTurn lets the result start a turn by itself.
	StartsTurn bool
}

func (r OwedResult) jobID() string {
	switch r.Wake {
	case anchor.WorkerTaskFinished, anchor.LegFinished:
		return r.Subject
	default:
		return ""
	}
}

// OwedResults lists what a session is owed. It returns what it could read beside
// the error for what it could not.
type OwedResults func(ctx context.Context, sessionID string) ([]OwedResult, error)

// OwedTurns starts the turns that show sessions what they are owed. Nothing
// here records what was shown: every decision reads the open rows.
type OwedTurns struct {
	depsMu        sync.RWMutex
	list          OwedResults
	Nudges        *Nudges
	Subscriptions *WaitSubscriptions
	Deliveries    *WaitDeliveries
}

func (l *OwedTurns) setDeps(list OwedResults) { l.depsMu.Lock(); l.list = list; l.depsMu.Unlock() }

func (l *OwedTurns) results(ctx context.Context, sessionID string) ([]OwedResult, error) {
	l.depsMu.RLock()
	list := l.list
	l.depsMu.RUnlock()
	if list == nil {
		return nil, nil
	}
	return list(ctx, sessionID)
}

// Ask starts a turn when the session is owed a result that starts one, or ends
// the wait the result satisfies. It is asked after a result commits, when a
// turn ends, and at boot; whatever refuses the turn ends with one of those.
// Rows or a turn state that cannot be read are asked for again at the queue's
// next pass.
func (l *OwedTurns) Ask(ctx context.Context, sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if l == nil || sessionID == "" {
		return
	}
	if err := l.ask(ctx, sessionID); err != nil {
		slog.WarnContext(ctx, "read owed results", "session_id", sessionID, "error", err)
		l.Nudges.holdUnread(ctx, sessionID, pendingLoopWake{
			wake: anchor.LoopWake, asksOwed: true, dedupKey: wakeDedupKey{owner: sessionID, owed: true},
		}, err)
	}
}

func (l *OwedTurns) ask(ctx context.Context, sessionID string) error {
	owed, unread := l.results(ctx, sessionID)
	if len(owed) == 0 {
		return unread
	}
	// Past this point an unreadable turn counts as a blocked one, and nothing
	// asks again for a blocked session.
	if _, err := l.Nudges.Turns.hostTurnBlockedStatus(ctx, sessionID); err != nil {
		return err
	}
	for _, result := range owed {
		if result.EndsWait {
			l.Subscriptions.resolveOwedWait(ctx, sessionID, result)
		}
	}
	if _, resuming := l.Deliveries.waitWinner(sessionID); resuming {
		// The resumed turn opens with everything owed.
		return unread
	}
	if next, ok := startingResult(owed); ok {
		l.Nudges.nudgeOwed(ctx, sessionID, next)
	}
	return unread
}

// refresh aims a queued wake at what is owed now. The wake lapses when nothing
// open starts a turn.
func (l *OwedTurns) refresh(ctx context.Context, sessionID string, pending pendingLoopWake) (aimed pendingLoopWake, open bool, err error) {
	owed, unread := l.results(ctx, sessionID)
	next, ok := startingResult(owed)
	if !ok {
		return pending, false, unread
	}
	return pending.aimedAt(next), true, nil
}

func startingResult(owed []OwedResult) (OwedResult, bool) {
	for _, result := range owed {
		if result.StartsTurn {
			return result, true
		}
	}
	return OwedResult{}, false
}

func (p pendingLoopWake) aimedAt(result OwedResult) pendingLoopWake {
	p.wake, p.legID, p.completingJobID, p.env = result.Wake, result.Subject, result.jobID(), result.Env
	return p
}
