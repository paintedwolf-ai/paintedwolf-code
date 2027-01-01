package queryengine

import (
	"context"
	"errors"
	"slices"

	"github.com/lycaon/lycaon/internal/watch"
)

// deliveries offers fires to their readers and keeps those that could not be
// offered. It stores the end of a subscription with the notice that it owes.
type deliveries struct {
	live      *roster
	authority authority
	fires     fireBuilder
	store     DurableStore
	retained  RetainedBodyStore
	arbiter   PresentationArbiter
}

// offer keeps a fire that could not be offered and names when it is
// tried again.
func (d *deliveries) offer(ctx context.Context, sub *Subscription, fires ...DeliveryEnvelope) {
	var undelivered []DeliveryEnvelope
	for _, env := range fires {
		if err := d.offerOne(ctx, sub, env); err != nil {
			undelivered = append(undelivered, env)
		}
	}
	if len(undelivered) == 0 {
		return
	}
	d.live.mu.Lock()
	// Another fire may have failed while these were tried; these are older.
	sub.Undelivered = append(undelivered, sub.Undelivered...)
	d.live.deadlines.Upsert(watch.KindSubscriptionDelivery, sub.WatchID, d.live.clock.Now().Add(retryDelays[len(retryDelays)-1]))
	d.live.mu.Unlock()
	d.live.scheduled()
}

func (d *deliveries) retry(ctx context.Context, watchID string) {
	d.live.mu.Lock()
	sub := d.live.byID[watchID]
	if sub == nil {
		d.live.mu.Unlock()
		return
	}
	fires := sub.Undelivered
	sub.Undelivered = nil
	d.live.mu.Unlock()
	d.offer(ctx, sub, fires...)
}

// offerOne offers one fire under its presentation ID. An error means that the
// fire is still owed and the next attempt offers it under the same ID.
func (d *deliveries) offerOne(ctx context.Context, sub *Subscription, env DeliveryEnvelope) error {
	d.live.mu.Lock()
	withdrawn := sub.State == StateTerminal && sub.Terminal.withdrawsFires() && env.Reason != DeliveryTerminal
	d.live.mu.Unlock()
	if withdrawn {
		return d.withdraw(ctx, env)
	}
	prepared, end, offer, err := d.prepare(ctx, sub, env)
	if end != nil {
		// The reader learns of the end after the fire that came before it.
		defer d.offer(ctx, sub, *end)
	}
	if errors.Is(err, ErrAuthorityRevoked) {
		prepared, offer, err = d.withholdRevoked(ctx, sub, env, statementEnd(err))
	}
	if err != nil || !offer {
		return err
	}
	if d.arbiter != nil {
		if err := d.arbiter.Present(ctx, prepared.PresentationID, prepared); err != nil {
			return err
		}
	}
	return d.settle(ctx, prepared)
}

// prepare rechecks authority and visibility before a fire is offered
// and loads its rows. It returns false when an evaluation under the narrower
// visibility replaces the fire, and the notice of an end that it stored.
func (d *deliveries) prepare(ctx context.Context, sub *Subscription, env DeliveryEnvelope) (prepared DeliveryEnvelope, end *DeliveryEnvelope, offer bool, err error) {
	if env.Reason == DeliveryTerminal {
		return env, end, true, nil
	}
	route, err := d.authority.route(ctx, sub)
	if err != nil {
		return env, end, false, err
	}
	if _, err := d.authority.readmit(ctx, route, sub.Request); err != nil {
		if !errors.Is(err, errInvalidStatement) {
			return env, end, false, err
		}
		if end, err = d.storeEnd(ctx, sub, TerminalSQLError); err != nil {
			return env, end, false, err
		}
	}
	if env.Reason != DeliveryBasisChanged {
		if env.VisibilityFingerprint == "" || route.VisibilityFingerprint == "" {
			return env, end, false, ErrAuthorityRevoked
		}
		if route.VisibilityFingerprint != env.VisibilityFingerprint {
			env, offer, err := d.withholdNarrowed(ctx, sub, env, route)
			return env, end, offer, err
		}
	}
	if err := loadRetainedRows(ctx, d.retained, &env); err != nil {
		return env, end, false, err
	}
	return env, end, true, nil
}

// withholdNarrowed keeps back a fire captured under another visibility. A live
// subscription evaluates again and replaces it; one that has ended says that its
// basis changed.
func (d *deliveries) withholdNarrowed(ctx context.Context, sub *Subscription, env DeliveryEnvelope, route RouteContext) (DeliveryEnvelope, bool, error) {
	if d.live.reconsider(sub) {
		return env, false, nil
	}
	notice := basisChangedInPlace(env, route)
	if d.store != nil {
		if err := d.store.ReplaceFireWithNotice(ctx, notice); err != nil {
			return env, false, err
		}
	}
	return notice, true, nil
}

// withholdRevoked drops a fire that its reader may no longer see. A live
// subscription ends with its notice. One that has ended
// says so in place of the fire.
func (d *deliveries) withholdRevoked(ctx context.Context, sub *Subscription, env DeliveryEnvelope, reason TerminalReason) (DeliveryEnvelope, bool, error) {
	d.live.mu.Lock()
	ended := sub.State == StateTerminal
	d.live.mu.Unlock()
	if !ended {
		return env, false, d.endAndOffer(ctx, sub, reason)
	}
	if err := d.dropRows(ctx, env); err != nil {
		return env, false, err
	}
	notice := d.fires.terminalNotice(sub, reason)
	notice.PresentationID = env.PresentationID
	return notice, true, nil
}

// withdraw removes a fire that was never offered.
func (d *deliveries) withdraw(ctx context.Context, env DeliveryEnvelope) error {
	if err := d.dropRows(ctx, env); err != nil {
		return err
	}
	if err := d.settle(ctx, env); err != nil {
		return err
	}
	d.live.lookAgain(env.Handle)
	return nil
}

func (d *deliveries) dropRows(ctx context.Context, env DeliveryEnvelope) error {
	if env.RetainedBodyHandle == "" || d.retained == nil {
		return nil
	}
	return d.retained.DeleteRetainedRows(ctx, env.RetainedBodyHandle)
}

// settle records that the engine is done with a fire. A fire offered to its
// reader stays until a message shows it.
func (d *deliveries) settle(ctx context.Context, env DeliveryEnvelope) error {
	if d.store == nil || env.PresentationID == "" {
		return nil
	}
	return d.store.CommitPresentation(ctx, env.PresentationID)
}

// stale holds the unshown fires of a watch that were captured under another
// visibility, until release. One that a wait holds is being shown and stays.
func (d *deliveries) stale(ctx context.Context, watchID, fingerprint string) (fires []DeliveryEnvelope, release func(), err error) {
	if d.store == nil {
		return nil, func() {}, nil
	}
	fires, err = d.store.FiresUnderOtherVisibility(ctx, watchID, fingerprint)
	if err != nil {
		return nil, func() {}, err
	}
	var held []func()
	fires = slices.DeleteFunc(fires, func(env DeliveryEnvelope) bool {
		if env.Reason == DeliveryTerminal || env.Reason == DeliveryBasisChanged {
			return true
		}
		if d.arbiter == nil {
			return false
		}
		release, ok := d.arbiter.Hold(ctx, env)
		if ok {
			held = append(held, release)
		}
		return !ok
	})
	return fires, func() {
		for _, release := range held {
			release()
		}
	}, nil
}

// takeBackPaused puts one notice in the place of the fires that the reader of a
// paused subscription may no longer see as they are. What they told is owed
// again, for the first look after the pause. The caller has the turn of sub.
func (d *deliveries) takeBackPaused(ctx context.Context, sub *Subscription, reader RouteContext) error {
	fires, release, err := d.stale(ctx, sub.WatchID, reader.VisibilityFingerprint)
	defer release()
	if err != nil || len(fires) == 0 {
		return err
	}
	d.live.mu.Lock()
	cand := sub.cloneForCandidate()
	d.live.mu.Unlock()
	takenBack, _, err := d.takeBack(ctx, cand, fires)
	if err != nil {
		return err
	}
	notice := basisChangedInPlace(fires[0], reader)
	err = d.store.TakeBackPaused(ctx, cand, notice, takenBack[1:])
	switch {
	case errors.Is(err, ErrFireShown), errors.Is(err, ErrSubscriptionGone), d.live.adoptStoredEnd(sub, err):
		// The next reader finds what became of the fires.
		return nil
	case err != nil:
		return err
	}
	d.live.mu.Lock()
	sub.Armed, sub.Occurrences = cand.Armed, cand.Occurrences
	d.live.mu.Unlock()
	d.offer(ctx, sub, notice)
	d.live.collectAgain(sub.Route.SessionID)
	return nil
}

// takeBack undoes on cand what these fires had settled. It returns the
// fires to delete and the bytes of their rows.
func (d *deliveries) takeBack(ctx context.Context, cand *Subscription, fires []DeliveryEnvelope) (takenBack []string, freed int64, err error) {
	for _, env := range fires {
		switch env.Reason {
		case DeliverySatisfied:
			cand.Armed = true
		case DeliveryOccurrences:
			if err := loadRetainedRows(ctx, d.retained, &env); err != nil {
				return nil, 0, err
			}
			cand.Occurrences.Owed = append(cand.Occurrences.Owed, env.Rows...)
			for _, key := range env.OccurrenceKeys {
				cand.Occurrences.Owed = append(cand.Occurrences.Owed, Row{OccurrenceEpoch: key.Epoch, OccurrenceSeq: key.Seq})
			}
		case DeliveryChanged, DeliveryEpochReset, DeliveryOverflow, DeliveryFirstAnswer, DeliveryIncomplete, DeliveryBasisChanged, DeliveryTerminal:
		}
		takenBack = append(takenBack, env.PresentationID)
		freed += env.RowBytes
	}
	return takenBack, freed, nil
}

// end durably persists terminal state together with the owed
// terminal notice before mutating live sub, then attempts immediate delivery.
// If store persistence fails it returns false so the caller's defer retains
// uncommitted pending facts; a notice that is not delivered is tried again, also
// after a restart.
func (d *deliveries) end(ctx context.Context, sub *Subscription, reason TerminalReason) bool {
	return d.endAndOffer(ctx, sub, reason) == nil
}

func (d *deliveries) endAndOffer(ctx context.Context, sub *Subscription, reason TerminalReason) error {
	notice, err := d.storeEnd(ctx, sub, reason)
	if notice != nil {
		d.offer(ctx, sub, *notice)
	}
	return err
}

// storeEnd stores the end of sub with the notice it owes and returns the
// notice, or none when sub had already ended or was deleted with its session.
func (d *deliveries) storeEnd(ctx context.Context, sub *Subscription, reason TerminalReason) (*DeliveryEnvelope, error) {
	d.live.mu.Lock()
	if sub.State == StateTerminal {
		d.live.mu.Unlock()
		return nil, nil
	}
	d.live.endRegistrationLocked(sub, reason)
	notice := d.fires.terminalNotice(sub, reason)
	d.live.mu.Unlock()

	if d.store != nil {
		err := d.store.CancelWithNoticeAtomic(ctx, sub.WatchID, reason, &notice)
		if errors.Is(err, ErrSubscriptionGone) {
			d.live.forget(sub)
			return nil, nil
		}
		if d.live.adoptStoredEnd(sub, err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}

	d.live.mu.Lock()
	ended := sub.State == StateTerminal
	if !ended {
		d.live.terminateLocked(sub, reason)
	}
	d.live.mu.Unlock()
	d.forgetWithdrawn(ctx, sub)
	if ended {
		return nil, nil
	}
	return &notice, nil
}

// forgetWithdrawn drops what is kept in memory of the fires that the end of sub
// took back, and gives the session's other subscriptions the room.
func (d *deliveries) forgetWithdrawn(ctx context.Context, sub *Subscription) {
	if d.arbiter != nil {
		d.arbiter.ForgetWithdrawn(ctx, sub.WatchID)
	}
	d.live.collectAgain(sub.Route.SessionID)
}
