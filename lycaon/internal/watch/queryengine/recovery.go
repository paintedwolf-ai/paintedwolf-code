package queryengine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch"
)

// RestoreFromStore restores active subscriptions, completed one-shot owners
// with unconsumed retrievals, durable retrievals, pin counts, and uncommitted
// pending deliveries (including owed terminal notices) into a fresh Engine.
//
// It FAILS CLOSED when evaluator or catalog bindings are missing, when durable
// state is malformed, or when re-authorization fails — revoked or invalid
// subscriptions are terminated in the store and never inserted or presented.
func (e *Engine) RestoreFromStore(ctx context.Context) (int, error) {
	if e.store == nil {
		return 0, nil
	}
	if e.evaluator == nil || e.catalog == nil {
		return 0, ErrAuthorityUnavailable
	}
	subs, retrievals, err := e.store.LoadActive(ctx)
	if err != nil {
		return 0, err
	}

	authorizedRoutes := map[string]RouteContext{}
	restoredCount := 0

	for _, sub := range subs {
		currentRoute, routeErr := e.resolveLiveRoute(ctx, sub)
		if routeErr != nil {
			if errors.Is(routeErr, ErrAuthorityOutage) {
				// Transient outage: fail closed WITHOUT terminating valid subscriptions.
				return restoredCount, routeErr
			}
			if sub.State != StateTerminal {
				notice := e.buildOwedTerminalNotice(sub, TerminalAuthorityLost)
				if cErr := e.store.CancelWithNoticeAtomic(ctx, sub.WatchID, TerminalAuthorityLost, &notice); cErr != nil {
					return restoredCount, cErr
				}
			}
			continue
		}

		// Fail closed: every restored subscription (including completed retrieval
		// owners) MUST re-authorize under current bindings.
		auth, aErr := e.evaluator.Authorize(ctx, currentRoute, sub.Request)
		if errors.Is(aErr, ErrAuthorityOutage) {
			return restoredCount, aErr
		}
		if aErr != nil || !auth.Compiled || len(auth.Withheld) > 0 || len(auth.Removed) > 0 {
			term := TerminalAuthorityLost
			if len(auth.Removed) > 0 {
				term = TerminalRelationRemoved
			}
			if sub.State != StateTerminal {
				notice := e.buildOwedTerminalNotice(sub, term)
				if cErr := e.store.CancelWithNoticeAtomic(ctx, sub.WatchID, term, &notice); cErr != nil {
					return restoredCount, cErr
				}
			}
			continue
		}
		ana, ref := sqlshape.Analyze(sub.Request, e.catalog, auth)
		if ref != nil {
			term := TerminalAuthorityLost
			if ref.Reason == sqlshape.RefusalRelationRemoved {
				term = TerminalRelationRemoved
			}
			if sub.State != StateTerminal {
				notice := e.buildOwedTerminalNotice(sub, term)
				if cErr := e.store.CancelWithNoticeAtomic(ctx, sub.WatchID, term, &notice); cErr != nil {
					return restoredCount, cErr
				}
			}
			continue
		}
		sub.Analysis = ana
		sub.StatementHash = StatementHashWithDB(sub.Request.Database, ana.NormalizedSQL, ana.Mode, sub.Request.Params, sub.Request.Attached)
		authorizedRoutes[sub.WatchID] = currentRoute

		if sub.State == StateTerminal && sub.Terminal == TerminalCompleted {
			// Completed one-shot owner with unconsumed retrievals: keep in subsByID
			// for ReadRetrievalHandle authority checks and pin accounting, but do NOT
			// schedule evaluations or count as an active watch.
			e.mu.Lock()
			e.subsByID[sub.WatchID] = sub
			if sub.PinnedCount > 0 {
				e.projectPins[sub.Route.ProjectID] += sub.PinnedCount
			}
			e.mu.Unlock()
			continue
		}

		restoredCount++
		e.mu.Lock()
		e.subsByID[sub.WatchID] = sub
		e.subsByHandle[sub.Handle] = sub
		if sub.InvocationID != "" {
			e.byInvocation[sub.Route.SessionID+"\x00"+sub.InvocationID] = sub.WatchID
		}
		if sub.Class == ClassHost {
			e.orderHost = append(e.orderHost, sub.WatchID)
		} else {
			e.orderAgent = append(e.orderAgent, sub.WatchID)
		}
		if sub.PinnedCount > 0 {
			e.projectPins[sub.Route.ProjectID] += sub.PinnedCount
		}
		if !sub.ExpiresAt.IsZero() && sub.State != StateTerminal {
			e.deadlines.Upsert(watch.KindWatchExpiry, sub.WatchID, sub.ExpiresAt)
		}
		if sub.State != StateTerminal && sub.State != StatePaused {
			sub.PendingEval = true
			sub.HasExternalAdvance = true
			if currentRoute.VisibilityFingerprint != "" && currentRoute.VisibilityFingerprint != sub.Route.VisibilityFingerprint {
				rCopy := currentRoute
				sub.PendingVisReason = VisReadGrantChanged
				sub.PendingNewRoute = &rCopy
			}
		}
		e.mu.Unlock()
	}

	// Restore valid retrievals for both active subscriptions AND authorized
	// completed one-shot owners, accounting for pins and rejecting missing or
	// stale-visibility handles fail-closed while preserving unrelated pins.
	for _, ret := range retrievals {
		currentRoute, ok := authorizedRoutes[ret.WatchID]
		if !ok {
			continue
		}
		if currentRoute.VisibilityFingerprint == "" || ret.VisibilityFingerprint == "" ||
			currentRoute.VisibilityFingerprint != ret.VisibilityFingerprint {
			e.mu.Lock()
			newSubPins := 0
			if owner, exists := e.subsByID[ret.WatchID]; exists {
				newSubPins = owner.PinnedCount - ret.PinnedCount
				if newSubPins < 0 {
					newSubPins = 0
				}
			}
			e.mu.Unlock()
			if cErr := e.store.ConsumeRetrievalAtomic(ctx, ret.Handle, ret.WatchID, newSubPins); cErr != nil {
				return restoredCount, cErr
			}
			if ret.RetainedBodyHandle != "" && e.retained != nil {
				if dErr := e.retained.DeleteRetainedRows(ctx, ret.RetainedBodyHandle); dErr != nil {
					return restoredCount, dErr
				}
			}
			e.mu.Lock()
			if owner, exists := e.subsByID[ret.WatchID]; exists {
				if ret.PinnedCount > 0 {
					e.projectPins[ret.ProjectID] -= ret.PinnedCount
					if e.projectPins[ret.ProjectID] < 0 {
						e.projectPins[ret.ProjectID] = 0
					}
				}
				owner.PinnedCount = newSubPins
			}
			e.mu.Unlock()
			continue
		}
		e.mu.Lock()
		e.retrievals[ret.Handle] = ret
		if ret.PinnedCount > 0 {
			if owner, exists := e.subsByID[ret.WatchID]; exists && owner.PinnedCount == 0 {
				owner.PinnedCount += ret.PinnedCount
				e.projectPins[ret.ProjectID] += ret.PinnedCount
			}
		}
		e.mu.Unlock()
	}

	// Drain durable wake work written before crash/restart (lost-hint recovery).
	wakeRows, wErr := e.store.DrainWakeWork(ctx, 512)
	if wErr != nil {
		return restoredCount, wErr
	}
	for _, wr := range wakeRows {
		dbOp, storeName := e.wakeWorkTarget(wr.Store)
		e.SignalAdvance(AdvanceEvent{
			Kind:           AdvanceKind(wr.AdvanceKind),
			Store:          StoreKey{Database: dbOp, Store: storeName, Table: wr.Table},
			Revision:       wr.Revision,
			CausalWatchIDs: wr.CausalWatchIDs,
		})
	}

	// Recover actual persisted pending deliveries (including completed one-shots
	// and owed terminal notices) independently of evaluation state.
	pendingDeliveries, pErr := e.store.LoadPendingDeliveries(ctx)
	if pErr != nil {
		return restoredCount, pErr
	}
	for _, rec := range pendingDeliveries {
		owner := rec.Subscription
		if existing, ok := e.Subscription(owner.WatchID); ok {
			owner = existing
		}
		if err := e.emitOrPark(ctx, owner, rec.Envelope); err != nil {
			// Leave pending delivery in watch_query_pending_deliveries for retry.
			e.mu.Lock()
			if owner.State != StateTerminal {
				owner.PendingEval = true
			}
			e.mu.Unlock()
		}
	}
	return restoredCount, nil
}

// RecoverOnBoot assigns a new boot identity and schedules every live
// subscription to evaluate once against its committed state without replaying
// occurrences or dropping pins.
func (e *Engine) RecoverOnBoot(newBootID string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if newBootID == "" {
		newBootID = fmt.Sprintf("boot-%d", e.clock.Now().UnixNano())
	}
	e.bootID = newBootID
	count := 0
	for _, sub := range e.subsByID {
		if sub.State == StateTerminal || sub.State == StatePaused {
			continue
		}
		sub.PendingEval = true
		sub.HasExternalAdvance = true
		count++
	}
	return count
}

func (e *Engine) resolveLiveRoute(ctx context.Context, sub *Subscription) (RouteContext, error) {
	if e.liveRouteResolver != nil {
		return e.liveRouteResolver(ctx, sub)
	}
	if e.routeResolver != nil {
		route, ok := e.routeResolver(ctx, sub)
		if !ok {
			return RouteContext{}, ErrAuthorityRevoked
		}
		return route, nil
	}
	return sub.Route, nil
}

func (e *Engine) buildOwedTerminalNotice(sub *Subscription, reason TerminalReason) DeliveryEnvelope {
	pres := PresentationReference
	if sub.Class == ClassHost {
		pres = PresentationPrimary
	}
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
		PresentationClass:     pres,
		PresentationID:        fmt.Sprintf("pres_term_%s_%s", sub.WatchID, reason),
		DeliveredAt:           e.clock.Now(),
	}
}

func (e *Engine) wakeWorkTarget(rawStore string) (database, store string) {
	if strings.HasPrefix(rawStore, "$db/") {
		return rawStore, "main"
	}
	if rawStore == "" || strings.EqualFold(rawStore, "main") {
		return e.defaultWakeDatabase, "main"
	}
	return rawStore, rawStore
}
