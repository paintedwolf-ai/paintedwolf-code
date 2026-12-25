package queryengine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/lycaon/lycaon/internal/watch"
)

// RestoreFromStore restores the live subscriptions, those that ended with a
// fire no message has shown, and the fires that were never offered into a fresh
// Engine. It returns the number of live ones.
//
// It fails closed when evaluator or catalog bindings are missing and when an end
// cannot be stored. A subscription that is revoked or whose stored state does not
// decode ends in the store with its owed notice and shows nothing else.
func (e *Engine) RestoreFromStore(ctx context.Context) (int, error) {
	if e.store == nil {
		return 0, nil
	}
	if e.evaluator == nil || e.catalog == nil {
		return 0, ErrAuthorityUnavailable
	}
	subs, err := e.store.LoadSubscriptions(ctx)
	if err != nil {
		return 0, err
	}
	live := 0
	for _, sub := range subs {
		if err := e.restoreSubscription(ctx, sub); err != nil {
			return live, err
		}
		if sub.State != StateTerminal {
			live++
		}
	}

	// Drain durable wake work written before crash/restart (lost-hint recovery).
	wakeRows, err := e.store.DrainWakeWork(ctx, 512)
	if err != nil {
		return live, err
	}
	for _, row := range wakeRows {
		e.SignalHostAdvance(row)
	}

	fires, err := e.store.LoadPendingDeliveries(ctx)
	if err != nil {
		return live, err
	}
	for _, env := range fires {
		if sub, ok := e.Subscription(env.WatchID); ok {
			e.deliverOrRetry(ctx, sub, env)
		}
	}
	e.scheduled()
	return live, nil
}

// restoreSubscription reauthorizes a live subscription and schedules one
// evaluation. One whose authority cannot be read stays and is asked about again
// before it evaluates, so it holds up no other. One that has ended is only
// indexed, so that a wait finds the fires it still owes; taking one rechecks
// authority. The watch of a wait ends, since its program is gone.
func (e *Engine) restoreSubscription(ctx context.Context, sub *Subscription) error {
	e.mu.Lock()
	e.indexLocked(sub)
	if sub.State == StateTerminal {
		e.mu.Unlock()
		return nil
	}
	if sub.DeliveryMode == DeliverToWait {
		e.mu.Unlock()
		return e.Cancel(ctx, sub.WatchID)
	}
	if sub.Unreadable != nil {
		e.mu.Unlock()
		slog.ErrorContext(ctx, "restore watched query", "watch_id", sub.WatchID, "error", sub.Unreadable)
		_, err := e.endWithNotice(ctx, sub, TerminalUnreadable)
		return err
	}
	if !sub.ExpiresAt.IsZero() {
		e.deadlines.Upsert(watch.KindWatchExpiry, sub.WatchID, sub.ExpiresAt)
	}
	sub.PendingEval = true
	e.mu.Unlock()

	err := e.admit(ctx, sub)
	switch {
	case errors.Is(err, ErrAuthorityRevoked):
		_, err := e.endWithNotice(ctx, sub, revocationReason(err))
		return err
	case err != nil:
		e.postpone(sub)
	}
	return nil
}

// admitRestored readmits a restored subscription whose authority could not be
// read before. It returns false while that lasts and when the authority is gone.
func (e *Engine) admitRestored(ctx context.Context, watchID string) bool {
	e.mu.Lock()
	sub := e.subsByID[watchID]
	admitted := sub != nil && sub.Analysis != nil
	e.mu.Unlock()
	if sub == nil || admitted {
		return admitted
	}
	err := e.admit(ctx, sub)
	if err == nil {
		return true
	}
	// Set first, so that an end that cannot be stored is not tried at once.
	e.postpone(sub)
	e.handleAuthorityFailure(ctx, sub, err)
	return false
}

// admit rechecks a restored subscription against its live route.
func (e *Engine) admit(ctx context.Context, sub *Subscription) error {
	route, err := e.resolveLiveRoute(ctx, sub)
	if err != nil {
		return err
	}
	analysis, err := e.readmit(ctx, route, sub.Request)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	sub.Analysis = analysis
	sub.StatementHash = StatementHashWithDB(sub.Request.Database, analysis.NormalizedSQL, analysis.Mode, sub.Request.Params, sub.Request.Attached)
	return nil
}

// postpone leaves sub as it is until its authority may be readable again.
func (e *Engine) postpone(sub *Subscription) {
	e.mu.Lock()
	defer e.mu.Unlock()
	sub.RetryAt = e.clock.Now().Add(retryDelays[len(retryDelays)-1])
}

func revocationReason(err error) TerminalReason {
	if errors.Is(err, errRelationRemoved) {
		return TerminalRelationRemoved
	}
	return TerminalAuthorityLost
}

func (e *Engine) resolveLiveRoute(ctx context.Context, sub *Subscription) (RouteContext, error) {
	if e.liveRouteResolver != nil {
		return e.liveRouteResolver(ctx, sub)
	}
	return sub.Route, nil
}

func (e *Engine) buildOwedTerminalNotice(sub *Subscription, reason TerminalReason) DeliveryEnvelope {
	mode := sub.Request.Mode
	if sub.Analysis != nil {
		mode = sub.Analysis.Mode
	}
	return DeliveryEnvelope{
		Handle:                sub.Handle,
		WatchID:               sub.WatchID,
		StatementHash:         sub.StatementHash,
		Mode:                  mode,
		Reason:                DeliveryTerminal,
		TerminalReason:        reason,
		ExceededLimit:         sub.exceededLimit,
		PositionToken:         opaquePositionToken(sub.Position, sub.LastEvalID),
		Complete:              sub.Complete,
		VisibilityFingerprint: sub.Route.VisibilityFingerprint,
		RecipientSessionID:    sub.Route.SessionID,
		RecipientOwnerID:      sub.Route.OwnerID,
		CapturedBootID:        e.bootID,
		PresentationID:        fmt.Sprintf("pres_term_%s_%s", sub.WatchID, reason),
		DeliveredAt:           e.clock.Now(),
	}
}
