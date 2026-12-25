package queryengine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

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

// errRelationRemoved is the revocation of a statement whose relation is gone.
var errRelationRemoved = fmt.Errorf("%w: relation removed", ErrAuthorityRevoked)

// ErrVisibilityChanged is returned when the fires that wait were captured under
// another visibility than their reader has now.
var ErrVisibilityChanged = errors.New("waiting fires were captured under another visibility")

// ErrScreeningUnavailable is returned when secret screening authority is
// missing; persistable rows must never be retained unscreened.
var ErrScreeningUnavailable = errors.New("secret screening authority unavailable")

// UnservedOutage reports the relations of a compiled statement that no owner
// serves at the moment. The statement passed its reader's reach.
func UnservedOutage(auth sqlshape.AuthorizerFacts) error {
	if len(auth.Unserved) == 0 {
		return nil
	}
	return fmt.Errorf("%w: no owner serves %s", ErrAuthorityOutage, strings.Join(auth.Unserved, ", "))
}

// readmit rechecks that route may still read what req reads. Only an answer
// revokes: a check that failed says neither yes nor no, and is an outage.
func (e *Engine) readmit(ctx context.Context, route RouteContext, req sqlshape.AnalyzeRequest) (*sqlshape.Analysis, error) {
	if e.evaluator == nil || e.catalog == nil {
		return nil, ErrAuthorityUnavailable
	}
	req.ReAdmission = true
	auth, err := e.evaluator.Authorize(ctx, route, req)
	switch {
	case isAuthorityFailure(err):
		return nil, err
	case err != nil:
		return nil, fmt.Errorf("%w: %w", ErrAuthorityOutage, err)
	case len(auth.Removed) > 0:
		return nil, errRelationRemoved
	}
	if err := UnservedOutage(auth); err != nil {
		return nil, err
	}
	analysis, refusal := sqlshape.Analyze(req, e.catalog, auth)
	switch {
	case refusal == nil:
		return analysis, nil
	case refusal.Reason == sqlshape.RefusalRelationRemoved:
		return nil, errRelationRemoved
	default:
		return nil, fmt.Errorf("%w: %w", ErrAuthorityRevoked, refusal)
	}
}

// buildEnvelope describes one fire with the rows it is about, as many as fit. The
// caller commits it together with the evaluation that produced it.
func (e *Engine) buildEnvelope(
	sub *Subscription,
	snap EvalSnapshot,
	reason DeliveryReason,
	rows []Row,
	change *ChangeDescription,
	overflow *OverflowNotice,
) DeliveryEnvelope {
	told, size := fittingRows(rows)
	var columns []string
	if told > 0 {
		columns = snap.Columns
	}
	total := len(rows)
	rows = rows[:told]
	return DeliveryEnvelope{
		RowBytes:              size,
		OmittedCount:          total - told,
		Handle:                sub.Handle,
		WatchID:               sub.WatchID,
		StatementHash:         sub.StatementHash,
		Mode:                  sub.Analysis.Mode,
		Reason:                reason,
		PositionToken:         opaquePositionToken(snap.Position, sub.LastEvalID),
		Complete:              snap.Complete,
		TotalCount:            total,
		DeliveredCount:        len(rows),
		Change:                change,
		Overflow:              overflow,
		Columns:               columns,
		Rows:                  rows,
		Untrusted:             slices.ContainsFunc(rows, func(r Row) bool { return r.Untrusted }),
		VisibilityFingerprint: sub.Route.VisibilityFingerprint,
		RecipientSessionID:    sub.Route.SessionID,
		RecipientOwnerID:      sub.Route.OwnerID,
		CapturedBootID:        e.bootID,
		PresentationID:        fmt.Sprintf("pres_%s_%s", sub.WatchID, uuid.NewString()),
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

// withholdNarrowed keeps back a fire captured under another visibility. A live
// subscription evaluates again and replaces it; one that has ended says that its
// basis changed.
func (e *Engine) withholdNarrowed(ctx context.Context, sub *Subscription, env DeliveryEnvelope, route RouteContext) (DeliveryEnvelope, bool, error) {
	if e.reconsider(sub) {
		return env, false, nil
	}
	notice := basisChangedInPlace(env, route)
	if e.store != nil {
		if err := e.store.ReplaceFireWithNotice(ctx, notice); err != nil {
			return env, false, err
		}
	}
	return notice, true, nil
}

// reconsider has a live subscription evaluate again under what its reader may
// see now. It returns false for one that has ended.
func (e *Engine) reconsider(sub *Subscription) bool {
	e.mu.Lock()
	live := sub.State != StateTerminal
	if live {
		sub.PendingEval = true
		sub.Full = false
	}
	e.mu.Unlock()
	if live {
		e.scheduled()
	}
	return live
}

func basisChangedInPlace(env DeliveryEnvelope, route RouteContext) DeliveryEnvelope {
	env.Reason, env.VisibilityReason = DeliveryBasisChanged, VisReadGrantChanged
	env.Columns, env.Rows, env.RetainedBodyHandle, env.OccurrenceKeys = nil, nil, "", nil
	env.TotalCount, env.DeliveredCount, env.CompactedCount, env.OmittedCount, env.RowBytes = 0, 0, 0, 0, 0
	env.Change, env.Overflow, env.Missed = nil, nil, nil
	env.VisibilityFingerprint = route.VisibilityFingerprint
	return env
}

// ReconsiderFires replaces the waiting fires of handle that its reader may no
// longer see as they are: a live subscription evaluates again, and one that has
// ended says that its basis changed.
func (e *Engine) ReconsiderFires(ctx context.Context, reader RouteContext, handle string) error {
	sub, err := e.AuthorizeHandle(ctx, reader, handle)
	if err != nil {
		return err
	}
	if e.reconsider(sub) || e.store == nil {
		return nil
	}
	fires, err := e.staleFires(ctx, sub.WatchID, reader.VisibilityFingerprint)
	if err != nil {
		return err
	}
	for _, env := range fires {
		if err := e.store.ReplaceFireWithNotice(ctx, basisChangedInPlace(env, reader)); err != nil {
			return err
		}
	}
	e.collectAgain(reader.SessionID)
	return nil
}

// ReconsiderVisibility evaluates again every subscription whose reader sees
// more or less than at its last evaluation. A wider view may already hold the
// answer, and no data advance would tell.
func (e *Engine) ReconsiderVisibility(ctx context.Context) {
	e.mu.Lock()
	var live []*Subscription
	for _, id := range e.order {
		if sub := e.subsByID[id]; sub != nil && sub.State != StateTerminal {
			live = append(live, sub)
		}
	}
	e.mu.Unlock()
	changed := false
	for _, sub := range live {
		route, err := e.resolveLiveRoute(ctx, sub)
		e.mu.Lock()
		// An unreadable authority is settled by the evaluation, which retries it.
		if err != nil || route.VisibilityFingerprint != sub.Route.VisibilityFingerprint {
			sub.PendingEval = true
			changed = true
		}
		e.mu.Unlock()
	}
	if changed {
		e.scheduled()
	}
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
	if err := e.settle(ctx, env); err != nil {
		return err
	}
	e.lookAgain(env.Handle)
	return nil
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
