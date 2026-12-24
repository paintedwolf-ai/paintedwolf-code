package queryengine

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/watch"
)

// RestoreFromStore restores the live subscriptions, those that ended with a
// fire no message has shown, and the fires that were never offered into a fresh
// Engine. It returns the number of live ones.
//
// It fails closed when evaluator or catalog bindings are missing, when durable
// state is malformed, and when re-authorization fails: a revoked subscription
// ends in the store with its owed notice and shows nothing else.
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
// evaluation. One that has ended is only indexed, so that a wait finds the fires
// it still owes; taking one rechecks authority.
func (e *Engine) restoreSubscription(ctx context.Context, sub *Subscription) error {
	if sub.State == StateTerminal {
		e.mu.Lock()
		e.indexLocked(sub)
		e.mu.Unlock()
		return nil
	}
	route, err := e.resolveLiveRoute(ctx, sub)
	if err == nil {
		sub.Analysis, err = e.readmit(ctx, route, sub.Request)
	}
	if errors.Is(err, ErrAuthorityRevoked) {
		reason := TerminalAuthorityLost
		switch {
		case errors.Is(err, errRelationRemoved):
			reason = TerminalRelationRemoved
		case errors.Is(err, errDefinitionChanged):
			reason = TerminalDefinitionChanged
		}
		notice := e.buildOwedTerminalNotice(sub, reason)
		if err := e.store.CancelWithNoticeAtomic(ctx, sub.WatchID, reason, &notice); err != nil {
			return err
		}
		e.mu.Lock()
		sub.State, sub.Terminal = StateTerminal, reason
		e.indexLocked(sub)
		e.mu.Unlock()
		return nil
	}
	if err != nil {
		// Nothing says that the authority is gone, so the subscription stays.
		return err
	}
	sub.StatementHash = StatementHashWithDB(sub.Request.Database, sub.Analysis.NormalizedSQL, sub.Analysis.Mode, sub.Request.Params, sub.Request.Attached)

	e.mu.Lock()
	defer e.mu.Unlock()
	e.indexLocked(sub)
	if !sub.ExpiresAt.IsZero() {
		e.deadlines.Upsert(watch.KindWatchExpiry, sub.WatchID, sub.ExpiresAt)
	}
	if sub.State == StatePaused {
		return nil
	}
	sub.PendingEval = true
	sub.HasExternalAdvance = true
	if route.VisibilityFingerprint != "" && route.VisibilityFingerprint != sub.Route.VisibilityFingerprint {
		sub.PendingVisReason = VisReadGrantChanged
		sub.PendingNewRoute = &route
	}
	return nil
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
