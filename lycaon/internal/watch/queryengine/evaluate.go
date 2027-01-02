package queryengine

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch"
)

// evaluations runs the queries of subscriptions and settles what they answer.
type evaluations struct {
	live        *roster
	authority   authority
	fires       fireBuilder
	deliveries  *deliveries
	store       DurableStore
	keyProvider HostKeyProvider
	last        atomic.Int64 // the number of the last evaluation that settled
}

func (v *evaluations) watchKey(ctx context.Context, watchID string) ([]byte, error) {
	if v.keyProvider == nil {
		return nil, errors.New("host key provider is nil")
	}
	rootKey, err := v.keyProvider.HostWatchKey(ctx)
	if err != nil {
		return nil, err
	}
	return DeriveWatchHMACKey(rootKey, watchID)
}

// refusedEvaluation refuses a query for what its evaluation says about it. An
// error that says nothing about the query is returned as it is.
func refusedEvaluation(err error) (*sqlshape.Refusal, error) {
	var denied *recordrelations.NotAvailableError
	if errors.As(err, &denied) {
		// Such as a read that a person has to approve each time.
		return &sqlshape.Refusal{
			Reason: sqlshape.RefusalRelationNotWatchable, Relation: string(denied.Relation), CatalogReason: sqlshape.NonWatchableWithheld,
		}, nil
	}
	var failed *EvalError
	if isAuthorityFailure(err) || !errors.As(err, &failed) {
		return nil, err
	}
	if failed.Code == EvalErrBudget {
		return &sqlshape.Refusal{Reason: sqlshape.RefusalBudget, Limit: failed.Limit}, nil
	}
	if failed.Refused != nil {
		return failed.Refused, nil
	}
	return &sqlshape.Refusal{Reason: sqlshape.RefusalQueryFails, SQLError: string(failed.Code)}, nil
}

// initial looks once at a subscription that is being registered. When that gives
// no answer the look stays owed, and the subscription starts without one.
func (v *evaluations) initial(ctx context.Context, sub *Subscription) ([]DeliveryEnvelope, *sqlshape.Refusal, error) {
	snap, err := v.authority.evaluator.Evaluate(ctx, sub.Route, sub)
	if err != nil {
		refusal, err := refusedEvaluation(err)
		return nil, refusal, err
	}
	if refusal := cmp.Or(snap.Unbound, neverDue(snap)); refusal != nil {
		return nil, refusal, nil
	}
	valid, err := v.authority.evaluator.ValidateBasis(ctx, sub.Route, snap)
	if err != nil {
		return nil, nil, err
	}
	if !valid || snap.awaitsSource() && !tells(sub, snap) {
		v.live.mu.Lock()
		sub.Pending.Eval = true
		v.live.mu.Unlock()
		v.owe(sub, snap, valid)
		return nil, nil, nil
	}

	unread, _, err := v.unread(ctx, sub)
	if err != nil {
		return nil, nil, err
	}
	var key []byte
	if sub.Analysis.Mode == sqlshape.ModeChange {
		if key, err = v.watchKey(ctx, sub.WatchID); err != nil {
			return nil, nil, err
		}
	}
	if refusal := snap.indexRows(key, sub.Analysis); refusal != nil {
		return nil, refusal, nil
	}
	v.live.mu.Lock()
	defer v.live.mu.Unlock()
	if snap.Complete {
		// What changed during the registration is part of its first answer.
		sub.Position = snap.Position.Clone()
	}
	sub.LastEvalID = v.last.Add(1)
	fires := v.settle(sub, snap, key, unread, false)
	sub.updateDueTime(snap, false)
	return fires, nil, nil
}

// tells reports whether a look has something to tell although it did not read
// everything. An occurrence is told whatever else is missing.
func tells(sub *Subscription, snap EvalSnapshot) bool {
	if sub.Analysis.Mode == sqlshape.ModeOccurrence {
		return hasUnexaminedOccRows(snap.Rows, sub.Occurrences.ExaminedThrough)
	}
	return sub.Analysis.Mode == sqlshape.ModeSatisfied && sub.Armed && snap.decides()
}

// settle moves sub to the answer. While more may be read without a change, the
// next look stays owed.
func (v *evaluations) settle(sub *Subscription, snap EvalSnapshot, key []byte, unread int64, viewChanged bool) []DeliveryEnvelope {
	fires := v.fires.settle(sub, snap, key, unread, viewChanged)
	if snap.awaitsSource() && sub.State != StateTerminal {
		sub.Pending.Eval = true
		sub.Retry.At = v.live.sourceRetry()
	}
	return fires
}

// owe leaves a look that gave no answer to the next one. Sources that changed
// meanwhile are read again at once, and one that could not be read a while later.
func (v *evaluations) owe(sub *Subscription, snap EvalSnapshot, valid bool) {
	v.live.mu.Lock()
	defer v.live.mu.Unlock()
	if !valid {
		sub.undecided, sub.Retry.At = &Undecided{InputsChanging: true}, v.live.clock.Now()
		return
	}
	sub.undecided, sub.Retry.At = &Undecided{Incomplete: snap.Gaps}, v.live.sourceRetry()
}

// run evaluates a subscription once and settles the answer. Whatever ends it
// before the answer is stored leaves the work pending.
func (v *evaluations) run(ctx context.Context, watchID string) {
	v.live.mu.Lock()
	sub, ok := v.live.byID[watchID]
	if !ok || sub.Registering || sub.State == StateTerminal || sub.Paused {
		v.live.mu.Unlock()
		return
	}
	// Taken before the evaluation runs; an advance that arrives meanwhile sets it anew.
	taken := sub.Pending
	sub.Pending = PendingWork{}

	// Every exit gives back what was taken, unless the answer was stored or
	// nothing had changed. A look that was thrown away sets its own time.
	committed, owed := false, false
	defer func() {
		if !committed {
			v.live.mu.Lock()
			if sub.State != StateTerminal {
				sub.Pending.giveBack(taken)
				if now := v.live.clock.Now(); !sub.Paused && !owed && !sub.Retry.At.After(now) {
					sub.Retry.At = now.Add(retryDelays[0])
				}
			}
			v.live.mu.Unlock()
		}
	}()

	v.live.mu.Unlock()

	// The live route and the fires of another view are read for every evaluation,
	// so a change of what the reader may see needs no signal of its own.
	live, err := v.authority.route(ctx, sub)
	if errors.Is(err, ErrAuthorityRevoked) {
		committed = v.authorityFailed(ctx, sub, err)
		return
	}
	if errors.Is(err, ErrAuthorityOutage) {
		v.live.postpone(sub)
		return
	}
	if err != nil {
		v.hostFailed(ctx, sub, err)
		return
	}
	stale, release, err := v.deliveries.stale(ctx, sub.WatchID, live.VisibilityFingerprint)
	defer release()
	if err != nil {
		v.hostFailed(ctx, sub, err)
		return
	}
	viewChanged := len(stale) > 0 || live.VisibilityFingerprint != sub.Route.VisibilityFingerprint

	// Marked before the count is read, so a fire that is read meanwhile finds the
	// mark and takes it away.
	v.live.mu.Lock()
	sub.Full = true
	v.live.mu.Unlock()
	unread, held, err := v.unread(ctx, sub)
	if err == nil && unread >= MaxUnreadBytes && !viewChanged {
		if err = v.store.Hold(ctx, sub.WatchID); err == nil {
			// Reading a fire brings the turn back, with everything that is pending.
			committed = true
			v.live.mu.Lock()
			if sub.State != StateTerminal {
				sub.Pending.giveBack(taken)
			}
			v.live.mu.Unlock()
			return
		}
	}
	v.live.mu.Lock()
	sub.Full = false
	v.live.mu.Unlock()
	if err != nil {
		v.hostFailed(ctx, sub, err)
		return
	}

	// The answer settles on a copy, so sub changes only once it is stored.
	v.live.mu.Lock()
	if sub.State == StateTerminal {
		committed = true
		v.live.mu.Unlock()
		return
	}
	cand := sub.cloneForCandidate()
	if viewChanged {
		cand.Route = live
	}
	v.live.mu.Unlock()

	if viewChanged {
		analysis, err := v.authority.readmit(ctx, cand.Route, cand.Request)
		if err != nil {
			committed = v.authorityFailed(ctx, sub, err)
			return
		}
		cand.Analysis = analysis
	}

	// Taken back before the read, which then includes what is owed again.
	takenBack, freed, err := v.deliveries.takeBack(ctx, cand, stale)
	if err != nil {
		v.hostFailed(ctx, sub, err)
		return
	}

	// The look that may arm a condition again reads the time as of the fire. Time
	// that passed while the condition held would keep it from ending.
	awaited, lastFire := cand.awaitsEmpty(), cand.AnchorTime
	if awaited {
		cand.AnchorTime = v.live.clock.Now()
	}
	// Execute evaluation at one read basis against the candidate.
	snap, err := v.authority.evaluator.Evaluate(ctx, cand.Route, cand)
	cand.AnchorTime = lastFire

	if isAuthorityFailure(err) || errors.Is(err, errInvalidStatement) {
		committed = v.authorityFailed(ctx, sub, err)
		return
	}
	if err != nil {
		var ee *EvalError
		if errors.As(err, &ee) && ee.Code == EvalErrBudget {
			v.live.mu.Lock()
			sub.exceededLimit = ee.Limit
			v.live.mu.Unlock()
			if v.deliveries.end(ctx, sub, TerminalBudget) {
				committed = true
			}
			return
		}
		if v.sqlFailed(ctx, sub) {
			committed = true
		}
		return
	}

	// Validate basis before committing.
	valid, vErr := v.authority.evaluator.ValidateBasis(ctx, cand.Route, snap)
	if isAuthorityFailure(vErr) {
		committed = v.authorityFailed(ctx, sub, vErr)
		return
	}
	if vErr != nil {
		v.hostFailed(ctx, sub, vErr)
		return
	}
	if !valid || snap.awaitsSource() && !tells(cand, snap) {
		v.owe(sub, snap, valid)
		owed = true
		return
	}

	unread -= freed
	goesOn := held && unread < MaxUnreadBytes
	if goesOn && (taken.DueReached || snap.Position.AnyAdvanced(cand.Position)) {
		// What changed meanwhile was not looked at, so a condition that holds now
		// is told.
		cand.Armed = true
	}
	var key []byte
	if cand.Analysis.Mode == sqlshape.ModeChange {
		if key, err = v.watchKey(ctx, sub.WatchID); err != nil {
			v.hostFailed(ctx, sub, err)
			return
		}
	}

	if snap.indexRows(key, cand.Analysis) != nil {
		committed = v.deliveries.end(ctx, sub, TerminalSQLError)
		return
	}

	// Commit rule checks on isolated candidate (live sub untouched).
	v.live.mu.Lock()
	if sub.State == StateTerminal {
		committed = true
		v.live.mu.Unlock()
		return
	}
	if sub.Paused {
		v.live.mu.Unlock()
		return
	}
	if !snap.Position.AtLeast(cand.Position) {
		// Stale/regressed position: defer restores full pending facts.
		v.live.mu.Unlock()
		return
	}
	somethingChanged := snap.Position.AnyAdvanced(cand.Position) ||
		viewChanged ||
		snap.Complete != cand.Complete ||
		cand.LastBootID != v.fires.bootID ||
		taken.DueReached ||
		goesOn ||
		cand.awaitsEmpty() ||
		cand.State == StateReconciling ||
		cand.State == StateWaitingForCompleteness ||
		(cand.Analysis.Mode == sqlshape.ModeOccurrence && (snap.HasMorePages || len(cand.Occurrences.Owed) > 0 || snap.OccurrenceEpoch != cand.Occurrences.Epoch || snap.LatestOccurrenceSeq > cand.Occurrences.ExaminedThrough || hasUnexaminedOccRows(snap.Rows, cand.Occurrences.ExaminedThrough)))

	if !somethingChanged {
		committed = true
		sub.Retry = Retry{}
		if snap.Complete {
			sub.undecided = nil
		}
		v.live.mu.Unlock()
		return
	}

	cand.Retry = Retry{}
	cand.LastBootID = v.fires.bootID
	cand.LastEvalID = v.last.Add(1)

	cand.Pending.Eval = false
	envelopes := v.settle(cand, snap, key, unread, viewChanged)
	cand.updateDueTime(snap, awaited)
	v.live.mu.Unlock()

	// Persist the isolated candidate and its pending fires before publishing.
	if v.store != nil {
		if err := v.store.CommitEvaluationAtomic(ctx, cand, envelopes, EvaluationSettles{TakenBack: takenBack, Held: goesOn}); err != nil {
			// A fire that a message showed meanwhile is told, so the next look, at
			// once, does not take it back.
			if errors.Is(err, errSubscriptionPaused) || errors.Is(err, ErrFireShown) {
				owed = true
				return
			}
			if errors.Is(err, ErrSubscriptionGone) {
				committed = true
				v.live.forget(sub)
				return
			}
			if v.live.adoptStoredEnd(sub, err) {
				committed = true
				return
			}
			v.hostFailed(ctx, sub, err)
			return
		}
	}
	committed = true
	if freed > 0 {
		v.live.collectAgain(sub.Route.SessionID)
	}

	// A subscription that ended meanwhile keeps its end; its fires are stored and
	// still owed.
	v.live.mu.Lock()
	if sub.State == StateTerminal {
		v.live.mu.Unlock()
		v.deliveries.offer(ctx, sub, envelopes...)
		return
	}
	sub.applyCandidateCommit(cand)
	if sub.DueAt != nil && sub.State != StateTerminal {
		v.live.deadlines.Upsert(watch.KindSubscriptionDue, sub.WatchID, *sub.DueAt)
	} else {
		v.live.deadlines.Remove(watch.KindSubscriptionDue, sub.WatchID)
	}
	if sub.State == StateTerminal {
		v.live.unscheduleLocked(sub.WatchID)
	}
	v.live.mu.Unlock()

	v.deliveries.offer(ctx, sub, envelopes...)
}

// unread returns the bytes of rows that sub's session has not read, and whether
// they had stopped sub from collecting.
func (v *evaluations) unread(ctx context.Context, sub *Subscription) (int64, bool, error) {
	if v.store == nil {
		return 0, false, nil
	}
	return v.store.Unread(ctx, sub.Route.SessionID, sub.WatchID)
}

// authorityFailed ends a watch whose authority is gone and keeps one
// that only lost its sources for now. An outage does not count as an SQL
// failure, so it never ends a valid watch.
func (v *evaluations) authorityFailed(ctx context.Context, sub *Subscription, err error) bool {
	if reason := statementEnd(err); reason != "" {
		return v.deliveries.end(ctx, sub, reason)
	}
	v.live.postpone(sub)
	return false
}

// hostFailed puts off a look that the host could not finish. A change of what the
// query reads brings it back earlier.
func (v *evaluations) hostFailed(ctx context.Context, sub *Subscription, err error) {
	if ctx.Err() != nil {
		return
	}
	v.live.mu.Lock()
	failures := sub.Retry.HostFailures
	delay := watch.RetryDelay(failures)
	sub.Retry.HostFailures++
	sub.Retry.At = v.live.clock.Now().Add(delay)
	v.live.mu.Unlock()
	switch {
	case failures == 0:
		slog.WarnContext(ctx, "a watched query could not be looked at", "watch_id", sub.WatchID, "error", err, "retry_after", delay)
	case delay == time.Minute && watch.RetryDelay(failures-1) < delay:
		slog.ErrorContext(ctx, "a watched query still cannot be looked at", "watch_id", sub.WatchID, "error", err, "retry_after", delay)
	}
}

func (v *evaluations) sqlFailed(ctx context.Context, sub *Subscription) bool {
	v.live.mu.Lock()
	sub.Retry.SQLFailures++
	if sub.Retry.SQLFailures >= MaxConsecutiveSQLFail {
		v.live.mu.Unlock()
		return v.deliveries.end(ctx, sub, TerminalSQLError)
	}
	idx := sub.Retry.SQLFailures - 1
	if idx >= len(retryDelays) {
		idx = len(retryDelays) - 1
	}
	sub.Retry.At = v.live.clock.Now().Add(retryDelays[idx])
	v.live.mu.Unlock()
	return false
}
