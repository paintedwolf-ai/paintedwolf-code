package queryengine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch"
)

func (e *Engine) watchKeyFor(ctx context.Context, watchID string) ([]byte, error) {
	if e.keyProvider == nil {
		return nil, errors.New("host key provider is nil")
	}
	rootKey, err := e.keyProvider.HostWatchKey(ctx)
	if err != nil {
		return nil, err
	}
	return DeriveWatchHMACKey(rootKey, watchID)
}

func (e *Engine) runReconcilingEval(ctx context.Context, sub *Subscription) (*DeliveryEnvelope, *sqlshape.Refusal, error) {
	// Every candidate snapshot MUST validate before publication (never accept an unvalidated retry).
	const maxRegValidationAttempts = 1 + len(retryDelays)
	var snap EvalSnapshot
	validated := false
	for attempt := 0; attempt < maxRegValidationAttempts; attempt++ {
		var err error
		snap, err = e.evaluator.Evaluate(ctx, sub.Route, sub)
		if err != nil {
			if isAuthorityFailure(err) {
				return nil, nil, err
			}
			var ee *EvalError
			if errors.As(err, &ee) && ee.Code == EvalErrBudget {
				return nil, &sqlshape.Refusal{Reason: sqlshape.RefusalBudget}, nil
			}
			return nil, &sqlshape.Refusal{Reason: sqlshape.RefusalInvalidSQL}, nil
		}
		e.mu.Lock()
		sub.EvaluationCount++
		e.mu.Unlock()

		valid, vErr := e.evaluator.ValidateBasis(ctx, sub.Route, snap)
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
		e.mu.Lock()
		sub.State = StateReconciling
		sub.Contended = true
		sub.PendingEval = true
		e.mu.Unlock()
		return nil, nil, nil
	}

	var key []byte
	if sub.Analysis.Mode == sqlshape.ModeChange {
		var err error
		if key, err = e.watchKeyFor(ctx, sub.WatchID); err != nil {
			return nil, nil, err
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !snap.Complete && len(snap.Branches) == 0 {
		sub.State = StateWaitingForCompleteness
		sub.Position = snap.Position.Clone()
		sub.Complete = false
		return nil, nil, nil
	}

	sub.Position = snap.Position.Clone()
	sub.Complete = snap.Complete
	sub.State = StateArmed
	e.evalSeq++
	sub.LastEvalID = e.evalSeq
	e.updateDueTime(sub, snap)

	switch sub.Analysis.Mode {
	case sqlshape.ModeChange:
		sub.takeBaseline(key, snap)
		return nil, nil, nil

	case sqlshape.ModeSatisfied:
		rows, holds := satisfiedRows(snap)
		if !holds {
			sub.Armed = true
			return nil, nil, nil
		}
		sub.Armed = false
		env := e.buildEnvelope(sub, snap, DeliverySatisfied, rows, nil, nil, nil)
		if !sub.Repeat {
			sub.end(TerminalCompleted)
		}
		return &env, nil, nil

	case sqlshape.ModeOccurrence:
		return e.applyOccurrenceEval(sub, snap, nil), nil, nil
	}
	return nil, nil, nil
}

func (e *Engine) evaluateByID(ctx context.Context, watchID string) {
	e.mu.Lock()
	sub, ok := e.subsByID[watchID]
	if !ok || sub.Registering || sub.State == StateTerminal || sub.Paused {
		e.mu.Unlock()
		return
	}
	visReason := sub.PendingVisReason
	newRoute := sub.PendingNewRoute
	catVer := sub.PendingCatalogVer
	dueReached := sub.PendingDueReached
	hasExternal := sub.HasExternalAdvance
	causalSet := make([]string, 0, len(sub.PendingCausalIDs))
	for id := range sub.PendingCausalIDs {
		causalSet = append(causalSet, id)
	}
	slices.Sort(causalSet)

	// Clear pending flags before running (new advances arriving during eval will re-set).
	sub.PendingEval = false
	sub.PendingVisReason = ""
	sub.PendingNewRoute = nil
	sub.PendingCatalogVer = 0
	sub.PendingDueReached = false
	sub.PendingCausalIDs = nil
	sub.HasExternalAdvance = false

	// Default-retain ALL uncommitted pending facts on EVERY exit unless this
	// evaluation explicitly commits durably or completes as a clean no-op
	// (Decision 294).
	committed := false
	defer func() {
		if !committed {
			e.mu.Lock()
			if sub.State != StateTerminal {
				restorePendingFactsLocked(sub, visReason, newRoute, catVer, dueReached, hasExternal, causalSet)
				if now := e.clock.Now(); !sub.RetryAt.After(now) {
					sub.RetryAt = now.Add(retryDelays[0])
				}
			}
			e.mu.Unlock()
		}
	}()

	// Causal cycle check (SD21 §12): persist cancellation + owed terminal notice
	// BEFORE mutating live sub.
	if len(causalSet) > 0 && !hasExternal && slices.Contains(causalSet, sub.WatchID) {
		e.mu.Unlock()
		if e.terminateWithNotice(ctx, sub, TerminalFeedsOwnDelivery) {
			committed = true
		}
		return
	}
	e.mu.Unlock()

	// The live route is read for every evaluation, so a change of what the reader
	// may see needs no signal of its own.
	if e.liveRouteResolver != nil {
		live, err := e.resolveLiveRoute(ctx, sub)
		if errors.Is(err, ErrAuthorityRevoked) {
			committed = e.handleAuthorityFailure(ctx, sub, err)
			return
		}
		if err != nil {
			e.postpone(sub)
			return
		}
		if live.VisibilityFingerprint != sub.Route.VisibilityFingerprint && visReason == "" {
			visReason = VisReadGrantChanged
		}
		if visReason != "" {
			newRoute = &live
		}
	}

	// Stage an isolated candidate copy so live sub is NEVER mutated before
	// durable persistence succeeds (Decision 278).
	e.mu.Lock()
	if sub.State == StateTerminal {
		committed = true
		e.mu.Unlock()
		return
	}
	cand := sub.cloneForCandidate()
	isVisAdvance := visReason != ""
	isCatAdvance := catVer > cand.CatalogVersion
	if isVisAdvance && newRoute != nil {
		cand.Route = *newRoute
		cand.VisibilityGeneration++
	}
	if isCatAdvance {
		cand.CatalogVersion = catVer
	}
	e.mu.Unlock()

	if isVisAdvance || isCatAdvance {
		readmitReq := cand.Request
		readmitReq.ReAdmission = true
		auth, err := e.evaluator.Authorize(ctx, cand.Route, readmitReq)
		if isAuthorityFailure(err) {
			committed = e.handleAuthorityFailure(ctx, sub, err)
			return
		}
		if err != nil {
			if e.handleSQLError(ctx, sub) {
				committed = true
			}
			return
		}
		analysis, refusal := sqlshape.Analyze(readmitReq, e.catalog, auth)
		if refusal != nil {
			term := TerminalAuthorityLost
			if refusal.Reason == sqlshape.RefusalRelationRemoved {
				term = TerminalRelationRemoved
			}
			if e.terminateWithNotice(ctx, sub, term) {
				committed = true
			}
			return
		}
		cand.Analysis = analysis
	}

	// Execute evaluation at one read basis against the candidate.
	snap, err := e.evaluator.Evaluate(ctx, cand.Route, cand)
	e.mu.Lock()
	sub.EvaluationCount++
	e.mu.Unlock()

	if isAuthorityFailure(err) {
		committed = e.handleAuthorityFailure(ctx, sub, err)
		return
	}
	if err != nil {
		var ee *EvalError
		if errors.As(err, &ee) && ee.Code == EvalErrBudget {
			if e.terminateWithNotice(ctx, sub, TerminalBudget) {
				committed = true
			}
			return
		}
		if e.handleSQLError(ctx, sub) {
			committed = true
		}
		return
	}

	if len(snap.Rows) > MaxEvaluationRows {
		if e.terminateWithNotice(ctx, sub, TerminalBudget) {
			committed = true
		}
		return
	}

	// Validate basis before committing.
	valid, vErr := e.evaluator.ValidateBasis(ctx, cand.Route, snap)
	if isAuthorityFailure(vErr) {
		committed = e.handleAuthorityFailure(ctx, sub, vErr)
		return
	}
	if vErr != nil || !valid {
		if e.handleContention(ctx, sub) {
			committed = true
		}
		return
	}

	if isVisAdvance && !snap.Complete && len(snap.Branches) == 0 {
		// What the reader sees now is not known yet. The next advance asks again.
		committed = true
		e.mu.Lock()
		if sub.State != StateTerminal {
			restorePendingFactsLocked(sub, visReason, newRoute, catVer, dueReached, hasExternal, causalSet)
			sub.PendingEval = false
		}
		e.mu.Unlock()
		return
	}

	var again []OccurrenceSpan
	var takenBack []string
	if isVisAdvance && e.store != nil {
		stale, err := e.store.FiresUnderOtherVisibility(ctx, sub.WatchID, cand.Route.VisibilityFingerprint)
		if err != nil {
			return
		}
		again, takenBack = e.takeBackFires(cand, stale)
	}
	var key []byte
	if cand.Analysis.Mode == sqlshape.ModeChange {
		if key, err = e.watchKeyFor(ctx, sub.WatchID); err != nil {
			return
		}
	}

	// Commit rule checks on isolated candidate (live sub untouched).
	e.mu.Lock()
	if sub.State == StateTerminal {
		committed = true
		e.mu.Unlock()
		return
	}
	if !snap.Position.AtLeast(cand.Position) {
		// Stale/regressed position: defer restores full pending facts.
		e.mu.Unlock()
		return
	}
	somethingChanged := snap.Position.AnyAdvanced(cand.Position) ||
		isVisAdvance ||
		isCatAdvance ||
		snap.Complete != cand.Complete ||
		cand.LastBootID != e.bootID ||
		dueReached ||
		cand.State == StateReconciling ||
		cand.State == StateWaitingForCompleteness ||
		(cand.Analysis.Mode == sqlshape.ModeOccurrence && (snap.HasMorePages || len(cand.PendingOccRows) > 0 || snap.OccurrenceEpoch != cand.OccurrenceEpoch || snap.LatestOccurrenceSeq > cand.ExaminedThrough || hasUnexaminedOccRows(snap.Rows, cand.ExaminedThrough)))

	if !somethingChanged {
		committed = true
		sub.ConsecutiveSQLFailures = 0
		sub.Contended = false
		sub.ContentionRetryIdx = 0
		sub.RetryAt = time.Time{}
		e.mu.Unlock()
		return
	}

	cand.ConsecutiveSQLFailures = 0
	cand.Contended = false
	cand.ContentionRetryIdx = 0
	cand.RetryAt = time.Time{}
	cand.LastBootID = e.bootID
	e.evalSeq++
	cand.LastEvalID = e.evalSeq
	e.updateDueTime(cand, snap)

	var envelopes []DeliveryEnvelope
	cand.PendingEval = false

	switch {
	case isVisAdvance:
		cand.Position = snap.Position.Clone()
		cand.Complete = snap.Complete
		cand.State = StateArmed
		notice := e.buildEnvelope(cand, snap, DeliveryBasisChanged, nil, nil, nil, causalSet)
		notice.VisibilityReason = visReason
		switch cand.Analysis.Mode {
		case sqlshape.ModeChange:
			cand.takeBaseline(key, snap)
			envelopes = append(envelopes, notice)
		case sqlshape.ModeSatisfied:
			env := e.applySatisfiedEval(cand, snap, causalSet)
			if env == nil {
				env = &notice
			}
			envelopes = append(envelopes, *env)
		case sqlshape.ModeOccurrence:
			envelopes = append(envelopes, notice)
			if env := e.applyOccurrenceEval(cand, snap, again); env != nil {
				env.CausalWatchIDs = appendSelfCausal(causalSet, cand.WatchID)
				envelopes = append(envelopes, *env)
			}
			if snap.HasMorePages && cand.State != StateTerminal {
				cand.PendingEval = true
			}
		}

	case !snap.Complete && len(snap.Branches) == 0:
		cand.Position = snap.Position.Clone()
		cand.Complete = false

	default:
		cand.Position = snap.Position.Clone()
		cand.Complete = snap.Complete
		if cand.State == StateWaitingForCompleteness || cand.State == StateReconciling {
			cand.State = StateArmed
			if cand.Analysis.Mode == sqlshape.ModeChange {
				cand.takeBaseline(key, snap)
				break
			}
		}
		switch cand.Analysis.Mode {
		case sqlshape.ModeSatisfied:
			if env := e.applySatisfiedEval(cand, snap, causalSet); env != nil {
				envelopes = append(envelopes, *env)
			}

		case sqlshape.ModeChange:
			if env := e.applyChangeEval(cand, snap, key, causalSet); env != nil {
				envelopes = append(envelopes, *env)
				if !cand.Repeat {
					cand.end(TerminalCompleted)
				}
			}

		case sqlshape.ModeOccurrence:
			if env := e.applyOccurrenceEval(cand, snap, nil); env != nil {
				env.CausalWatchIDs = appendSelfCausal(causalSet, cand.WatchID)
				envelopes = append(envelopes, *env)
			}
			if snap.HasMorePages && cand.State != StateTerminal {
				cand.PendingEval = true
			}
		}
	}
	e.mu.Unlock()

	// Persist the isolated candidate and its pending fires BEFORE publishing!
	if e.store != nil {
		if err := e.store.CommitEvaluationAtomic(ctx, cand, envelopes, takenBack); err != nil {
			if errors.Is(err, ErrSubscriptionGone) {
				committed = true
				e.forget(sub)
				return
			}
			if e.adoptStoredEnd(sub, err) {
				committed = true
				return
			}
			// Persistence failed: live sub stays untouched; defer restores FULL pending facts!
			return
		}
	}
	committed = true

	// A subscription that ended meanwhile keeps its end; its fires are stored and
	// still owed.
	e.mu.Lock()
	if sub.State == StateTerminal {
		e.mu.Unlock()
		e.deliverOrRetry(ctx, sub, envelopes...)
		return
	}
	sub.applyCandidateCommit(cand)
	if sub.DueAt != nil && sub.State != StateTerminal {
		e.deadlines.Upsert(watch.KindSubscriptionDue, sub.WatchID, *sub.DueAt)
	} else {
		e.deadlines.Remove(watch.KindSubscriptionDue, sub.WatchID)
	}
	if sub.State == StateTerminal {
		e.unscheduleLocked(sub.WatchID)
	}
	e.mu.Unlock()

	e.deliverOrRetry(ctx, sub, envelopes...)
}

// applySatisfiedEval reports the condition when it starts to hold.
func (e *Engine) applySatisfiedEval(sub *Subscription, snap EvalSnapshot, causalSet []string) *DeliveryEnvelope {
	rows, holds := satisfiedRows(snap)
	if !holds {
		sub.Armed = sub.Armed || sub.Repeat
		return nil
	}
	if !sub.Armed {
		return nil
	}
	sub.Armed = false
	env := e.buildEnvelope(sub, snap, DeliverySatisfied, rows, nil, nil, causalSet)
	if !sub.Repeat {
		sub.end(TerminalCompleted)
	} else if sub.Analysis.HasClockInput {
		sub.AnchorTime = snap.WallClock
		sub.PendingEval = true
	}
	return &env
}

// takeBackFires undoes on cand what its unshown fires had settled under another
// visibility. It returns the occurrences to report again and the fires to delete.
// A fire that a wait holds is being shown and stays.
func (e *Engine) takeBackFires(cand *Subscription, fires []DeliveryEnvelope) (again []OccurrenceSpan, takenBack []string) {
	for _, env := range fires {
		if env.Reason == DeliveryTerminal || env.Reason == DeliveryBasisChanged || e.arbiter != nil && !e.arbiter.TakeBack(env.PresentationID) {
			continue
		}
		takenBack = append(takenBack, env.PresentationID)
		switch {
		case env.Reason == DeliverySatisfied:
			cand.Armed = true
		case env.Span != nil:
			again = append(again, *env.Span)
		}
	}
	return again, takenBack
}

func (s *Subscription) takeBaseline(key []byte, snap EvalSnapshot) {
	if len(s.Analysis.KeyColumns) > 0 {
		indices := resolveKeyIndices(snap.Columns, s.Analysis.KeyColumns)
		s.Keyed, _ = BuildKeyedMap(key, snap.Rows, indices, s.Analysis.KeyDisclosure)
		return
	}
	s.Multiset = BuildRowMultiset(key, snap.Rows)
	s.ResultDigest = ResultDigest(snap.Columns, s.Multiset)
}

func (e *Engine) applyChangeEval(sub *Subscription, snap EvalSnapshot, key []byte, causalSet []string) *DeliveryEnvelope {
	want := map[sqlshape.Transition]bool{}
	for _, t := range sub.Analysis.Transitions {
		want[t] = true
	}

	var desc ChangeDescription
	var deliveredRows []Row

	if len(sub.Analysis.KeyColumns) > 0 {
		indices := resolveKeyIndices(snap.Columns, sub.Analysis.KeyColumns)
		curr, currRows := BuildKeyedMap(key, snap.Rows, indices, sub.Analysis.KeyDisclosure)
		desc, deliveredRows = DiffKeyed(sub.Keyed, curr, currRows, sub.Analysis.KeyDisclosure, sub.Analysis.KeyStability, sub.Analysis.Transitions)
		sub.Keyed = curr
	} else {
		curr := BuildRowMultiset(key, snap.Rows)
		desc = DiffMultiset(sub.Multiset, curr)
		sub.Multiset = curr
		sub.ResultDigest = ResultDigest(snap.Columns, curr)
		deliveredRows = snap.Rows
	}

	fired := (want[sqlshape.TransitionAdded] && desc.Added > 0) ||
		(want[sqlshape.TransitionRemoved] && desc.Removed > 0) ||
		(want[sqlshape.TransitionUpdated] && desc.Updated > 0) ||
		(want[sqlshape.TransitionBecameEmpty] && desc.BecameEmpty) ||
		(want[sqlshape.TransitionBecameNonEmpty] && desc.BecameNonEmpty)

	if !fired {
		return nil
	}
	env := e.buildEnvelope(sub, snap, DeliveryChanged, deliveredRows, &desc, nil, causalSet)
	return &env
}

// applyOccurrenceEval reports the occurrences after the ones examined already,
// and those that the taken-back fires in again had reported.
func (e *Engine) applyOccurrenceEval(sub *Subscription, snap EvalSnapshot, again []OccurrenceSpan) *DeliveryEnvelope {
	if snap.OccurrenceEpoch != "" && sub.OccurrenceEpoch != "" && snap.OccurrenceEpoch != sub.OccurrenceEpoch {
		sub.OccurrenceEpoch = snap.OccurrenceEpoch
		sub.ExaminedThrough = 0
		sub.DeliveredThrough = 0
		sub.PendingOccRows = nil
		if snap.LatestOccurrenceSeq > 0 || hasUnexaminedOccRows(snap.Rows, 0) {
			sub.PendingEval = true
		}
		env := e.buildEnvelope(sub, snap, DeliveryEpochReset, nil, nil, nil, nil)
		return &env
	}
	if sub.OccurrenceEpoch == "" && snap.OccurrenceEpoch != "" {
		sub.OccurrenceEpoch = snap.OccurrenceEpoch
	}

	if snap.OldestRetainedSeq > 0 && snap.OldestRetainedSeq > sub.ExaminedThrough+1 {
		gapFirst := sub.ExaminedThrough + 1
		gapLast := snap.OldestRetainedSeq - 1
		sub.ExaminedThrough = gapLast
		if snap.LatestOccurrenceSeq > gapLast || hasUnexaminedOccRows(snap.Rows, gapLast) {
			sub.PendingEval = true
		}
		overflow := &OverflowNotice{
			Epoch:        sub.OccurrenceEpoch,
			GapFirstSeq:  gapFirst,
			GapLastSeq:   gapLast,
			EligibleLost: "unknown",
		}
		env := e.buildEnvelope(sub, snap, DeliveryOverflow, nil, nil, overflow, nil)
		return &env
	}

	var newRows []Row
	maxExamined := sub.ExaminedThrough
	for _, r := range snap.Rows {
		if r.OccurrenceSeq > sub.ExaminedThrough || slices.ContainsFunc(again, func(s OccurrenceSpan) bool { return s.holds(r) }) {
			newRows = append(newRows, r)
		}
		if r.OccurrenceSeq > maxExamined {
			maxExamined = r.OccurrenceSeq
		}
	}
	if snap.LatestOccurrenceSeq > maxExamined && !snap.HasMorePages {
		maxExamined = snap.LatestOccurrenceSeq
	}
	sub.ExaminedThrough = maxExamined

	if len(newRows) > 0 {
		sub.PendingOccRows = append(sub.PendingOccRows, newRows...)
	}

	if len(sub.PendingOccRows) == 0 {
		if snap.EndOfOutput {
			env := e.buildEnvelope(sub, snap, DeliveryEndOfOutput, nil, nil, nil, nil)
			if !sub.Repeat {
				sub.end(TerminalCompleted)
			}
			return &env
		}
		return nil
	}

	var missed *MissedInstants
	toDeliver := sub.PendingOccRows
	if e.isCoalesceNewest(sub) && len(toDeliver) > 1 {
		newest := toDeliver[len(toDeliver)-1]
		distinct := map[int64]time.Time{}
		for _, r := range toDeliver {
			if r.DueInstant != nil {
				distinct[r.DueInstant.UnixNano()] = *r.DueInstant
			}
		}
		if len(distinct) > 1 {
			var times []time.Time
			for _, t := range distinct {
				times = append(times, t)
			}
			slices.SortFunc(times, func(a, b time.Time) int {
				if a.Before(b) {
					return -1
				}
				if a.After(b) {
					return 1
				}
				return 0
			})
			missed = &MissedInstants{
				Count: len(times) - 1,
				First: times[0],
				Last:  times[len(times)-1],
			}
		}
		toDeliver = []Row{newest}
	}

	sub.PendingOccRows = nil
	if last := toDeliver[len(toDeliver)-1]; last.OccurrenceSeq > sub.DeliveredThrough {
		sub.DeliveredThrough = last.OccurrenceSeq
	}

	env := e.buildEnvelope(sub, snap, DeliveryOccurrences, toDeliver, nil, nil, nil)
	env.Missed = missed
	env.Span = &OccurrenceSpan{Epoch: sub.OccurrenceEpoch, First: toDeliver[0].OccurrenceSeq, Last: toDeliver[len(toDeliver)-1].OccurrenceSeq}
	if !sub.Repeat && !snap.HasMorePages {
		sub.end(TerminalCompleted)
	}
	return &env
}

func (e *Engine) isCoalesceNewest(sub *Subscription) bool {
	if e.catalog == nil || sub.Analysis == nil {
		return false
	}
	for _, rel := range sub.Analysis.ReadRelations {
		if spec, ok := e.catalog.LookupRelation("main", rel); ok && spec.CoalesceNewest {
			return true
		}
	}
	return false
}

// terminateWithNotice durably persists terminal state together with the owed
// terminal notice BEFORE mutating live sub, then attempts immediate delivery.
// If store persistence fails it returns false so the caller's defer retains
// uncommitted pending facts; a notice that is not delivered is tried again, also
// after a restart.
func (e *Engine) terminateWithNotice(ctx context.Context, sub *Subscription, reason TerminalReason) bool {
	notice, err := e.endWithNotice(ctx, sub, reason)
	if err != nil {
		return false
	}
	if notice != nil {
		e.deliverOrRetry(ctx, sub, *notice)
	}
	return true
}

// endWithNotice stores the end of sub with the notice it owes and returns the
// notice, or none when sub had already ended or was deleted with its session.
func (e *Engine) endWithNotice(ctx context.Context, sub *Subscription, reason TerminalReason) (*DeliveryEnvelope, error) {
	e.mu.Lock()
	if sub.State == StateTerminal {
		e.mu.Unlock()
		return nil, nil
	}
	notice := e.buildOwedTerminalNotice(sub, reason)
	e.mu.Unlock()

	if e.store != nil {
		err := e.store.CancelWithNoticeAtomic(ctx, sub.WatchID, reason, &notice)
		if errors.Is(err, ErrSubscriptionGone) {
			e.forget(sub)
			return nil, nil
		}
		if e.adoptStoredEnd(sub, err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if sub.State == StateTerminal {
		return nil, nil
	}
	e.terminateLocked(sub, reason)
	return &notice, nil
}

func isAuthorityFailure(err error) bool {
	return errors.Is(err, ErrAuthorityOutage) || errors.Is(err, ErrAuthorityRevoked)
}

// handleAuthorityFailure ends a watch whose authority is gone and keeps one
// that only lost its sources for now. An outage counts neither as contention
// nor as an SQL failure, so it never ends a valid watch.
func (e *Engine) handleAuthorityFailure(ctx context.Context, sub *Subscription, err error) bool {
	if errors.Is(err, ErrAuthorityRevoked) {
		return e.terminateWithNotice(ctx, sub, revocationReason(err))
	}
	e.postpone(sub)
	return false
}

func (e *Engine) handleContention(ctx context.Context, sub *Subscription) bool {
	e.mu.Lock()
	sub.Contended = true
	if sub.ContentionRetryIdx >= len(retryDelays) {
		e.mu.Unlock()
		return e.terminateWithNotice(ctx, sub, TerminalUnsettledInputs)
	}
	delay := retryDelays[sub.ContentionRetryIdx]
	sub.ContentionRetryIdx++
	sub.RetryAt = e.clock.Now().Add(delay)
	e.mu.Unlock()
	return false
}

func (e *Engine) handleSQLError(ctx context.Context, sub *Subscription) bool {
	e.mu.Lock()
	sub.ConsecutiveSQLFailures++
	if sub.ConsecutiveSQLFailures >= MaxConsecutiveSQLFail {
		e.mu.Unlock()
		return e.terminateWithNotice(ctx, sub, TerminalSQLError)
	}
	idx := sub.ConsecutiveSQLFailures - 1
	if idx >= len(retryDelays) {
		idx = len(retryDelays) - 1
	}
	sub.RetryAt = e.clock.Now().Add(retryDelays[idx])
	e.mu.Unlock()
	return false
}

func (e *Engine) terminateLocked(sub *Subscription, reason TerminalReason) {
	sub.end(reason)
	e.unscheduleLocked(sub.WatchID)
}

func (e *Engine) updateDueTime(sub *Subscription, snap EvalSnapshot) {
	if !sub.Analysis.HasClockInput {
		sub.DueAt = nil
		return
	}
	dueAt, ok := ComputeDueTime(
		sub.Analysis.ClockComparisons,
		snap.ClockRows,
		snap.NextGeneratedDue,
		snap.WallClock,
		snap.MonoClock,
		sub.AnchorTime,
	)
	if !ok {
		sub.DueAt = nil
		return
	}
	sub.DueAt = &dueAt
}

func satisfiedRows(snap EvalSnapshot) ([]Row, bool) {
	if len(snap.Branches) > 0 {
		var combined []Row
		for _, br := range snap.Branches {
			if br.Complete && len(br.Rows) > 0 {
				combined = append(combined, br.Rows...)
			}
		}
		return combined, len(combined) > 0
	}
	if !snap.Complete {
		return nil, false
	}
	return snap.Rows, len(snap.Rows) > 0
}

func hasUnexaminedOccRows(rows []Row, examinedThrough int64) bool {
	for _, r := range rows {
		if r.OccurrenceSeq > examinedThrough {
			return true
		}
	}
	return false
}

func resolveKeyIndices(columns, keyCols []string) []int {
	indices := make([]int, len(keyCols))
	for i, k := range keyCols {
		indices[i] = -1
		for ci, c := range columns {
			if strings.EqualFold(c, k) {
				indices[i] = ci
				break
			}
		}
	}
	return indices
}

// restorePendingFactsLocked restores consumed pending route, visibility,
// catalog, deadline, and causal-ancestry facts on failure without overwriting
// any newer advance that arrived concurrently while the attempt was in flight.
func restorePendingFactsLocked(
	sub *Subscription,
	visReason VisibilityReason,
	newRoute *RouteContext,
	catVer int64,
	dueReached bool,
	hasExternal bool,
	causalSet []string,
) {
	sub.PendingEval = true
	if visReason != "" && sub.PendingVisReason == "" {
		sub.PendingVisReason = visReason
		sub.PendingNewRoute = newRoute
	}
	if catVer > sub.PendingCatalogVer {
		sub.PendingCatalogVer = catVer
	}
	if dueReached {
		sub.PendingDueReached = true
	}
	if hasExternal {
		sub.HasExternalAdvance = true
	}
	if len(causalSet) > 0 {
		if sub.PendingCausalIDs == nil {
			sub.PendingCausalIDs = map[string]bool{}
		}
		for _, id := range causalSet {
			sub.PendingCausalIDs[id] = true
		}
	}
}
