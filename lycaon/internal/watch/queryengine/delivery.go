package queryengine

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch"
)

// ErrAuthorityUnavailable is returned when a durable restore or a delivery
// lacks an authoritative evaluator or catalog binding (fail closed).
var ErrAuthorityUnavailable = errors.New("authoritative evaluator or catalog binding unavailable")

// ErrAuthorityOutage distinguishes a transient storage/resolver outage from
// durable revocation so live subscriptions are neither disclosed nor destroyed.
var ErrAuthorityOutage = errors.New("authority resolver temporarily unavailable")

// ErrAuthorityRevoked signals durable loss of principal, grant, profile,
// workspace, or root authority for a subscription.
var ErrAuthorityRevoked = errors.New("subscription authority revoked")

// These revocations say that what a statement reads is gone, or that a saved
// view in it was given another definition.
var (
	errRelationRemoved   = fmt.Errorf("%w: relation removed", ErrAuthorityRevoked)
	errDefinitionChanged = fmt.Errorf("%w: definition changed", ErrAuthorityRevoked)
)

// ErrScreeningUnavailable is returned when secret screening authority is
// missing; persistable rows must never be retained unscreened.
var ErrScreeningUnavailable = errors.New("secret screening authority unavailable")

// readmit rechecks that route may still read what req reads. An outage says
// neither yes nor no.
func (e *Engine) readmit(ctx context.Context, route RouteContext, req sqlshape.AnalyzeRequest) (*sqlshape.Analysis, error) {
	if e.evaluator == nil || e.catalog == nil {
		return nil, ErrAuthorityUnavailable
	}
	auth, err := e.evaluator.Authorize(ctx, route, req)
	switch {
	case errors.Is(err, ErrAuthorityOutage):
		return nil, err
	case err != nil:
		return nil, fmt.Errorf("%w: %w", ErrAuthorityRevoked, err)
	case len(auth.Removed) > 0:
		return nil, errRelationRemoved
	case len(auth.Redefined) > 0:
		return nil, errDefinitionChanged
	case !auth.Compiled || len(auth.Withheld) > 0:
		return nil, ErrAuthorityRevoked
	}
	analysis, refusal := sqlshape.Analyze(req, e.catalog, auth)
	switch {
	case refusal == nil:
		return analysis, nil
	case refusal.Reason == sqlshape.RefusalRelationRemoved:
		return nil, errRelationRemoved
	default:
		return nil, ErrAuthorityRevoked
	}
}

// buildEnvelope describes one fire with every row it is about. The caller
// commits it together with the evaluation that produced it.
func (e *Engine) buildEnvelope(
	sub *Subscription,
	snap EvalSnapshot,
	reason DeliveryReason,
	rows []Row,
	change *ChangeDescription,
	overflow *OverflowNotice,
	causalSet []string,
) DeliveryEnvelope {
	return DeliveryEnvelope{
		Handle:                sub.Handle,
		WatchID:               sub.WatchID,
		StatementHash:         sub.StatementHash,
		Mode:                  sub.Analysis.Mode,
		Reason:                reason,
		PositionToken:         opaquePositionToken(snap.Position, sub.LastEvalID),
		Complete:              snap.Complete,
		TotalCount:            len(rows),
		DeliveredCount:        len(rows),
		Change:                change,
		Overflow:              overflow,
		Rows:                  rows,
		Untrusted:             slices.ContainsFunc(rows, func(r Row) bool { return r.Untrusted }),
		VisibilityFingerprint: sub.Route.VisibilityFingerprint,
		RecipientSessionID:    sub.Route.SessionID,
		RecipientOwnerID:      sub.Route.OwnerID,
		CapturedBootID:        e.bootID,
		PresentationID:        fmt.Sprintf("pres_%s_%s", sub.WatchID, uuid.NewString()),
		CausalWatchIDs:        appendSelfCausal(causalSet, sub.WatchID),
		DeliveredAt:           e.clock.Now(),
	}
}

// prepareDelivery rechecks authority and visibility before a fire is offered
// and loads its rows. It returns false when an evaluation under the narrower
// visibility replaces the fire.
func (e *Engine) prepareDelivery(ctx context.Context, sub *Subscription, env DeliveryEnvelope) (DeliveryEnvelope, bool, error) {
	if env.Reason == DeliveryTerminal {
		return env, true, nil
	}
	route, err := e.resolveLiveRoute(ctx, sub)
	if err != nil {
		return env, false, err
	}
	if _, err := e.readmit(ctx, route, sub.Request); err != nil {
		return env, false, err
	}
	if env.Reason != DeliveryBasisChanged {
		if env.VisibilityFingerprint == "" || route.VisibilityFingerprint == "" {
			return env, false, ErrAuthorityRevoked
		}
		if route.VisibilityFingerprint != env.VisibilityFingerprint {
			return e.withholdNarrowed(ctx, sub, env, route)
		}
	}
	if err := loadRetainedRows(ctx, e.retained, &env); err != nil {
		return env, false, err
	}
	return env, true, nil
}

// withholdNarrowed drops the rows of a fire captured under a wider visibility.
// A live subscription evaluates again; one that has ended says that its basis
// changed.
func (e *Engine) withholdNarrowed(ctx context.Context, sub *Subscription, env DeliveryEnvelope, route RouteContext) (DeliveryEnvelope, bool, error) {
	e.mu.Lock()
	ended := sub.State == StateTerminal
	e.mu.Unlock()
	if !ended {
		if err := e.withdraw(ctx, env); err != nil {
			return env, false, err
		}
		e.mu.Lock()
		sub.PendingEval = true
		sub.PendingVisReason = VisReadGrantChanged
		sub.PendingNewRoute = &route
		e.mu.Unlock()
		e.scheduled()
		return env, false, nil
	}
	if err := e.dropRows(ctx, env); err != nil {
		return env, false, err
	}
	env.Reason = DeliveryBasisChanged
	env.VisibilityReason = VisReadGrantChanged
	env.Rows, env.RetainedBodyHandle, env.DeliveredCount = nil, "", 0
	env.VisibilityFingerprint = route.VisibilityFingerprint
	return env, true, nil
}

// withholdRevoked drops a fire that its reader may no longer see. A live
// subscription evaluates again and ends with its notice; one that has ended
// says so in place of the fire.
func (e *Engine) withholdRevoked(ctx context.Context, sub *Subscription, env DeliveryEnvelope) (DeliveryEnvelope, bool, error) {
	e.mu.Lock()
	ended := sub.State == StateTerminal
	e.mu.Unlock()
	if !ended {
		if err := e.withdraw(ctx, env); err != nil {
			return env, false, err
		}
		e.mu.Lock()
		sub.PendingEval = true
		sub.HasExternalAdvance = true
		e.mu.Unlock()
		e.scheduled()
		return env, false, nil
	}
	if err := e.dropRows(ctx, env); err != nil {
		return env, false, err
	}
	notice := e.buildOwedTerminalNotice(sub, TerminalAuthorityLost)
	notice.PresentationID = env.PresentationID
	return notice, true, nil
}

func (e *Engine) dropRows(ctx context.Context, env DeliveryEnvelope) error {
	if env.RetainedBodyHandle == "" || e.retained == nil {
		return nil
	}
	return e.retained.DeleteRetainedRows(ctx, env.RetainedBodyHandle)
}

// withdraw removes a fire that was never offered.
func (e *Engine) withdraw(ctx context.Context, env DeliveryEnvelope) error {
	if err := e.dropRows(ctx, env); err != nil {
		return err
	}
	return e.settle(ctx, env)
}

// settle records that the engine is done with a fire. A fire offered to its
// reader stays until a message shows it.
func (e *Engine) settle(ctx context.Context, env DeliveryEnvelope) error {
	if e.store == nil || env.PresentationID == "" {
		return nil
	}
	return e.store.CommitPresentation(ctx, env.PresentationID)
}

// deliver offers one fire under its presentation ID. An error means that the
// fire is still owed and the next attempt offers it under the same ID.
func (e *Engine) deliver(ctx context.Context, sub *Subscription, env DeliveryEnvelope) error {
	e.mu.Lock()
	withdrawn := sub.State == StateTerminal && sub.Terminal.withdrawsFires() && env.Reason != DeliveryTerminal
	e.mu.Unlock()
	if withdrawn {
		return e.withdraw(ctx, env)
	}
	prepared, offer, err := e.prepareDelivery(ctx, sub, env)
	if errors.Is(err, ErrAuthorityRevoked) {
		prepared, offer, err = e.withholdRevoked(ctx, sub, env)
	}
	if err != nil || !offer {
		return err
	}
	switch {
	case e.arbiter != nil:
		err = e.arbiter.Present(ctx, prepared.PresentationID, prepared)
	case e.onDelivery != nil:
		err = e.onDelivery(prepared)
	}
	if err != nil {
		return err
	}
	return e.settle(ctx, prepared)
}

// deliverOrRetry keeps a fire that could not be offered and names when it is
// tried again.
func (e *Engine) deliverOrRetry(ctx context.Context, sub *Subscription, fires ...DeliveryEnvelope) {
	var undelivered []DeliveryEnvelope
	for _, env := range fires {
		if err := e.deliver(ctx, sub, env); err != nil {
			undelivered = append(undelivered, env)
		}
	}
	if len(undelivered) == 0 {
		return
	}
	e.mu.Lock()
	// Another fire may have failed while these were tried; these are older.
	sub.Undelivered = append(undelivered, sub.Undelivered...)
	e.deadlines.Upsert(watch.KindSubscriptionDelivery, sub.WatchID, e.clock.Now().Add(retryDelays[len(retryDelays)-1]))
	e.mu.Unlock()
	e.scheduled()
}

func (e *Engine) retryDeliveries(ctx context.Context, watchID string) {
	e.mu.Lock()
	sub := e.subsByID[watchID]
	if sub == nil {
		e.mu.Unlock()
		return
	}
	fires := sub.Undelivered
	sub.Undelivered = nil
	e.mu.Unlock()
	e.deliverOrRetry(ctx, sub, fires...)
}

func appendSelfCausal(existing []string, selfID string) []string {
	out := make([]string, 0, len(existing)+1)
	out = append(out, existing...)
	if !slices.Contains(out, selfID) {
		out = append(out, selfID)
	}
	slices.Sort(out)
	return out
}
