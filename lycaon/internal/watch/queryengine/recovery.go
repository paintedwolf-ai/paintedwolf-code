package queryengine

import (
	"context"
	"errors"
	"log/slog"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/watch"
)

// RestoreFromStore restores the live subscriptions, those that ended with a
// fire no message has shown, and the fires that were never offered into a fresh
// Engine. It returns the number of live ones.
//
// It fails closed when evaluator or catalog bindings are missing. A subscription
// whose end cannot be stored is reported, watches nothing and waits for the next
// start; the others go on. A subscription that is revoked or whose stored state does not
// decode ends in the store with its owed notice and shows nothing else.
func (e *Engine) RestoreFromStore(ctx context.Context) (int, error) {
	if e.store == nil {
		return 0, nil
	}
	if e.authority.evaluator == nil || e.authority.catalog == nil {
		return 0, ErrAuthorityUnavailable
	}
	subs, err := e.store.LoadSubscriptions(ctx)
	if err != nil {
		return 0, err
	}
	live := 0
	unsettled := bootrecovery.Each(ctx, "watched query", subs, func(sub *Subscription) string { return sub.WatchID }, func(ctx context.Context, sub *Subscription) error {
		if err := e.restoreSubscription(ctx, sub); err != nil {
			e.live.forget(sub)
			return err
		}
		if sub.State != StateTerminal {
			live++
		}
		return nil
	})
	if _, fault := bootrecovery.SplitItems(unsettled); fault != nil {
		return live, unsettled
	}

	// Drain durable wake work written before crash/restart (lost-hint recovery).
	wakeRows, err := e.store.DrainWakeWork(ctx, 512)
	if err != nil {
		return live, errors.Join(unsettled, err)
	}
	for _, row := range wakeRows {
		e.SignalHostAdvance(row)
	}

	fires, err := e.store.LoadPendingDeliveries(ctx)
	unsettled = errors.Join(unsettled, err)
	if _, fault := bootrecovery.SplitItems(err); fault != nil {
		return live, unsettled
	}
	for _, env := range fires {
		if sub, ok := e.live.byWatch(env.WatchID); ok {
			e.deliveries.offer(ctx, sub, env)
		}
	}
	e.live.scheduled()
	return live, unsettled
}

// restoreSubscription reauthorizes a live subscription and schedules one
// evaluation. One whose authority cannot be read stays and is asked about again
// before it evaluates, so it holds up no other. One that has ended is only
// indexed, so that a wait finds the fires it still owes; taking one rechecks
// authority. The watch of a wait ends, since its program is gone.
func (e *Engine) restoreSubscription(ctx context.Context, sub *Subscription) error {
	e.live.mu.Lock()
	e.live.addLocked(sub)
	if sub.State == StateTerminal {
		e.live.mu.Unlock()
		return nil
	}
	if sub.DeliveryMode == DeliverToWait {
		e.live.mu.Unlock()
		return e.Cancel(ctx, sub.WatchID)
	}
	if sub.Unreadable != nil {
		e.live.mu.Unlock()
		slog.ErrorContext(ctx, "restore watched query", "watch_id", sub.WatchID, "error", sub.Unreadable)
		_, err := e.deliveries.storeEnd(ctx, sub, TerminalUnreadable)
		return err
	}
	if !sub.ExpiresAt.IsZero() {
		e.live.deadlines.Upsert(watch.KindWatchExpiry, sub.WatchID, sub.ExpiresAt)
	}
	sub.Pending.Eval = true
	e.live.mu.Unlock()

	err := e.admit(ctx, sub)
	if reason := statementEnd(err); reason != "" {
		_, err := e.deliveries.storeEnd(ctx, sub, reason)
		return err
	}
	if err != nil {
		e.live.postpone(sub)
	}
	return nil
}

// admitRestored readmits a restored subscription whose authority could not be
// read before. It returns false while that lasts and when the authority is gone.
func (e *Engine) admitRestored(ctx context.Context, watchID string) bool {
	e.live.mu.Lock()
	sub := e.live.byID[watchID]
	admitted := sub != nil && sub.Analysis != nil
	e.live.mu.Unlock()
	if sub == nil || admitted {
		return admitted
	}
	err := e.admit(ctx, sub)
	if err == nil {
		return true
	}
	// Set first, so that an end that cannot be stored is not tried at once.
	e.live.postpone(sub)
	e.evaluations.authorityFailed(ctx, sub, err)
	return false
}

// admit rechecks a restored subscription against its live route.
func (e *Engine) admit(ctx context.Context, sub *Subscription) error {
	route, err := e.authority.route(ctx, sub)
	if err != nil {
		return err
	}
	analysis, err := e.authority.readmit(ctx, route, sub.Request)
	if err != nil {
		return err
	}
	e.live.mu.Lock()
	defer e.live.mu.Unlock()
	sub.Analysis = analysis
	sub.StatementHash = StatementHash(sub.Request.Database, analysis.NormalizedSQL, analysis.Mode, sub.Request.Params, sub.Request.Attached)
	return nil
}
