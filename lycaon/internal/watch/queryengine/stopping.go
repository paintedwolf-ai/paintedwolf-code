package queryengine

import (
	"context"
	"database/sql"
	"errors"
	"slices"
)

// EndStoppedSessionsTx ends the subscriptions of sessions that a person stops,
// in the transaction that records the stop. Whatever interrupts the host, a
// stopped session has none left that could start it again.
func (e *Engine) EndStoppedSessionsTx(ctx context.Context, tx *sql.Tx, sessionIDs []string) error {
	if e.store == nil {
		return nil
	}
	return e.store.EndSessionsTx(ctx, tx, sessionIDs, TerminalSessionStopped, func(sub *Subscription) DeliveryEnvelope {
		return e.buildOwedTerminalNotice(sub, TerminalSessionStopped)
	})
}

// SessionsStopped follows a committed EndStoppedSessionsTx in memory and offers
// what the ended subscriptions still owe. Repeating it changes nothing.
func (e *Engine) SessionsStopped(ctx context.Context, sessionIDs []string) error {
	e.mu.Lock()
	for _, sub := range e.subsByID {
		if sub.State != StateTerminal && slices.Contains(sessionIDs, sub.Route.SessionID) {
			e.terminateLocked(sub, TerminalSessionStopped)
		}
	}
	e.mu.Unlock()
	if e.store == nil {
		return nil
	}
	fires, err := e.store.LoadPendingDeliveries(ctx)
	if err != nil {
		return err
	}
	for _, env := range fires {
		if !slices.Contains(sessionIDs, env.RecipientSessionID) {
			continue
		}
		if sub, ok := e.Subscription(env.WatchID); ok {
			e.deliverOrRetry(ctx, sub, env)
		}
	}
	return nil
}

// adoptStoredEnd ends sub in memory for the reason the store gives, when err
// says that it has ended there.
func (e *Engine) adoptStoredEnd(sub *Subscription, err error) bool {
	var ended *endedError
	if !errors.As(err, &ended) {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if sub.State != StateTerminal {
		e.terminateLocked(sub, ended.reason)
	}
	return true
}
