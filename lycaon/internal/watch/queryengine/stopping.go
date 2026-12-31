package queryengine

import (
	"context"
	"database/sql"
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
		return e.deliveries.fires.terminalNotice(sub, TerminalSessionStopped)
	})
}

// SessionsStopped follows a committed EndStoppedSessionsTx in memory and offers
// what the ended subscriptions still owe. Repeating it changes nothing.
func (e *Engine) SessionsStopped(ctx context.Context, sessionIDs []string) error {
	e.live.mu.Lock()
	for _, sub := range e.live.byID {
		if sub.State != StateTerminal && slices.Contains(sessionIDs, sub.Route.SessionID) {
			e.live.terminateLocked(sub, TerminalSessionStopped)
		}
	}
	e.live.mu.Unlock()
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
		if sub, ok := e.live.byWatch(env.WatchID); ok {
			e.deliveries.offer(ctx, sub, env)
		}
	}
	return nil
}
