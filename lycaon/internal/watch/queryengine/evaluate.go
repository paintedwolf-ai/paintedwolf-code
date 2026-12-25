package queryengine

import (
	"context"
	"errors"
	"sync/atomic"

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
	return &sqlshape.Refusal{Reason: sqlshape.RefusalInvalidSQL, SQLError: failed.Message}, nil
}

// initial evaluates a subscription that is being registered.
func (v *evaluations) initial(ctx context.Context, sub *Subscription) ([]DeliveryEnvelope, *sqlshape.Refusal, error) {
	// Every candidate snapshot must validate before publication (never accept an unvalidated retry).
	const maxRegValidationAttempts = 1 + len(retryDelays)
	var snap EvalSnapshot
	validated := false
	for attempt := 0; attempt < maxRegValidationAttempts; attempt++ {
		var err error
		snap, err = v.authority.evaluator.Evaluate(ctx, sub.Route, sub)
		if err != nil {
			refusal, err := refusedEvaluation(err)
			return nil, refusal, err
		}
		v.live.mu.Lock()
		sub.EvaluationCount++
		v.live.mu.Unlock()

		valid, vErr := v.authority.evaluator.ValidateBasis(ctx, sub.Route, snap)
		if vErr != nil {
			return nil, nil, vErr
		}
		if valid {
			validated = true
			break
		}
	}
	if !validated {
		if sub.Analysis.Mode == sqlshape.ModeChange {
			// Without a baseline, a change made after this answer would be lost.
			return nil, &sqlshape.Refusal{Reason: sqlshape.RefusalUnsettledInputs}, nil
		}
		v.live.mu.Lock()
		sub.State = StateReconciling
		sub.Pending.Eval = true
		v.live.mu.Unlock()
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
	v.live.mu.Lock()
	defer v.live.mu.Unlock()
	sub.LastEvalID = v.last.Add(1)
	fires := v.fires.settle(sub, snap, key, unread, "")
	sub.updateDueTime(snap, false)
	return fires, nil, nil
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
	// nothing had changed.
	committed := false
	defer func() {
		if !committed {
			v.live.mu.Lock()
			if sub.State != StateTerminal {
				sub.Pending.Eval = true
				sub.Pending.restore(taken)
				if now := v.live.clock.Now(); !sub.Retry.At.After(now) {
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
	if err != nil {
		v.live.postpone(sub)
		return
	}
	if v.authority.resolve == nil && taken.NewRoute != nil {
		live = *taken.NewRoute
	}
	stale, release, err := v.deliveries.stale(ctx, sub.WatchID, live.VisibilityFingerprint)
	defer release()
	if err != nil {
		return
	}
	if taken.VisReason == "" && (len(stale) > 0 || live.VisibilityFingerprint != sub.Route.VisibilityFingerprint) {
		taken.VisReason = VisReadGrantChanged
	}
	if taken.VisReason != "" {
		taken.NewRoute = &live
	}

	// Marked before the count is read, so a fire that is read meanwhile finds the
	// mark and takes it away.
	v.live.mu.Lock()
	sub.Full = true
	v.live.mu.Unlock()
	unread, held, err := v.unread(ctx, sub)
	if err == nil && unread >= MaxUnreadBytes && taken.VisReason == "" {
		if err = v.store.Hold(ctx, sub.WatchID); err == nil {
			// Reading a fire brings the turn back, with everything that is pending.
			committed = true
			v.live.mu.Lock()
			if sub.State != StateTerminal {
				sub.Pending.Eval = true
				sub.Pending.restore(taken)
			}
			v.live.mu.Unlock()
			return
		}
	}
	v.live.mu.Lock()
	sub.Full = false
	v.live.mu.Unlock()
	if err != nil {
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
	isVisAdvance := taken.VisReason != ""
	isCatAdvance := taken.CatalogVer > cand.CatalogVersion
	if isVisAdvance && taken.NewRoute != nil {
		cand.Route = *taken.NewRoute
		cand.VisibilityGeneration++
	}
	if isCatAdvance {
		cand.CatalogVersion = taken.CatalogVer
	}
	v.live.mu.Unlock()

	if isVisAdvance || isCatAdvance {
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
	v.live.mu.Lock()
	sub.EvaluationCount++
	v.live.mu.Unlock()

	if isAuthorityFailure(err) {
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
	if vErr != nil || !valid {
		if v.contended(ctx, sub) {
			committed = true
		}
		return
	}

	if isVisAdvance && !snap.decides() {
		// What the reader sees now is not known yet. The next advance asks again,
		// also one that arrived during this look.
		committed = true
		v.live.mu.Lock()
		if sub.State != StateTerminal {
			sub.Pending.restore(taken)
		}
		v.live.mu.Unlock()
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
			return
		}
	}

	// Commit rule checks on isolated candidate (live sub untouched).
	v.live.mu.Lock()
	if sub.State == StateTerminal {
		committed = true
		v.live.mu.Unlock()
		return
	}
	if !snap.Position.AtLeast(cand.Position) {
		// Stale/regressed position: defer restores full pending facts.
		v.live.mu.Unlock()
		return
	}
	somethingChanged := snap.Position.AnyAdvanced(cand.Position) ||
		isVisAdvance ||
		isCatAdvance ||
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
		v.live.mu.Unlock()
		return
	}

	cand.Retry = Retry{}
	cand.LastBootID = v.fires.bootID
	cand.LastEvalID = v.last.Add(1)

	cand.Pending.Eval = false
	envelopes := v.fires.settle(cand, snap, key, unread, taken.VisReason)
	cand.updateDueTime(snap, awaited)
	v.live.mu.Unlock()

	// Persist the isolated candidate and its pending fires before publishing.
	if v.store != nil {
		if err := v.store.CommitEvaluationAtomic(ctx, cand, envelopes, EvaluationSettles{TakenBack: takenBack, Held: goesOn}); err != nil {
			if errors.Is(err, ErrSubscriptionGone) {
				committed = true
				v.live.forget(sub)
				return
			}
			if v.live.adoptStoredEnd(sub, err) {
				committed = true
				return
			}
			// Persistence failed: live sub stays untouched; defer restores the full pending facts.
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
// that only lost its sources for now. An outage counts neither as contention
// nor as an SQL failure, so it never ends a valid watch.
func (v *evaluations) authorityFailed(ctx context.Context, sub *Subscription, err error) bool {
	if errors.Is(err, ErrAuthorityRevoked) {
		return v.deliveries.end(ctx, sub, revocationReason(err))
	}
	v.live.postpone(sub)
	return false
}

func (v *evaluations) contended(ctx context.Context, sub *Subscription) bool {
	v.live.mu.Lock()
	if sub.Retry.Contentions >= len(retryDelays) {
		v.live.mu.Unlock()
		return v.deliveries.end(ctx, sub, TerminalUnsettledInputs)
	}
	delay := retryDelays[sub.Retry.Contentions]
	sub.Retry.Contentions++
	sub.Retry.At = v.live.clock.Now().Add(delay)
	v.live.mu.Unlock()
	return false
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
