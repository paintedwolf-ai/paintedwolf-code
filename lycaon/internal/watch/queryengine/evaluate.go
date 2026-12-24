package queryengine

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/recordrelations"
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

func (e *Engine) runReconcilingEval(ctx context.Context, sub *Subscription) ([]DeliveryEnvelope, *sqlshape.Refusal, error) {
	// Every candidate snapshot MUST validate before publication (never accept an unvalidated retry).
	const maxRegValidationAttempts = 1 + len(retryDelays)
	var snap EvalSnapshot
	validated := false
	for attempt := 0; attempt < maxRegValidationAttempts; attempt++ {
		var err error
		snap, err = e.evaluator.Evaluate(ctx, sub.Route, sub)
		if err != nil {
			var denied *recordrelations.NotAvailableError
			if errors.As(err, &denied) {
				// Such as a read that a person has to approve each time.
				return nil, &sqlshape.Refusal{
					Reason: sqlshape.RefusalRelationNotWatchable, Relation: string(denied.Relation), CatalogReason: sqlshape.NonWatchableWithheld,
				}, nil
			}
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

	unread, _, err := e.unread(ctx, sub)
	if err != nil {
		return nil, nil, err
	}
	var key []byte
	if sub.Analysis.Mode == sqlshape.ModeChange {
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
		return []DeliveryEnvelope{env}, nil, nil

	case sqlshape.ModeOccurrence:
		return e.applyOccurrenceEval(sub, snap, unread), nil, nil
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

	// The live route and the fires of another view are read for every evaluation,
	// so a change of what the reader may see needs no signal of its own.
	live, err := e.resolveLiveRoute(ctx, sub)
	if errors.Is(err, ErrAuthorityRevoked) {
		committed = e.handleAuthorityFailure(ctx, sub, err)
		return
	}
	if err != nil {
		e.postpone(sub)
		return
	}
	if e.liveRouteResolver == nil && newRoute != nil {
		live = *newRoute
	}
	stale, err := e.staleFires(ctx, sub.WatchID, live.VisibilityFingerprint)
	if err != nil {
		return
	}
	if visReason == "" && (len(stale) > 0 || live.VisibilityFingerprint != sub.Route.VisibilityFingerprint) {
		visReason = VisReadGrantChanged
	}
	if visReason != "" {
		newRoute = &live
	}

	// Marked before the count is read, so a fire that is read meanwhile finds the
	// mark and takes it away.
	e.mu.Lock()
	sub.Full = true
	e.mu.Unlock()
	unread, held, err := e.unread(ctx, sub)
	if err == nil && unread >= MaxUnreadBytes && visReason == "" {
		if err = e.store.Hold(ctx, sub.WatchID); err == nil {
			// Reading a fire brings the turn back, with everything that is pending.
			committed = true
			e.mu.Lock()
			if sub.State != StateTerminal {
				restorePendingFactsLocked(sub, visReason, newRoute, catVer, dueReached, hasExternal, causalSet)
			}
			e.mu.Unlock()
			return
		}
	}
	e.mu.Lock()
	sub.Full = false
	e.mu.Unlock()
	if err != nil {
		return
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

	// Taken back before the read, which then includes what is owed again.
	takenBack, freed, err := e.takeBackFires(ctx, cand, stale)
	if err != nil {
		return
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

	unread -= freed
	goesOn := held && unread < MaxUnreadBytes
	if goesOn && (dueReached || snap.Position.AnyAdvanced(cand.Position)) {
		// What changed meanwhile was not looked at, so a condition that holds now
		// is told.
		cand.Armed = true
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
		goesOn ||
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
			for _, env := range e.applyOccurrenceEval(cand, snap, unread) {
				env.CausalWatchIDs = appendSelfCausal(causalSet, cand.WatchID)
				envelopes = append(envelopes, env)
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
			for _, env := range e.applyOccurrenceEval(cand, snap, unread) {
				env.CausalWatchIDs = appendSelfCausal(causalSet, cand.WatchID)
				envelopes = append(envelopes, env)
			}
			if snap.HasMorePages && cand.State != StateTerminal {
				cand.PendingEval = true
			}
		}
	}
	e.mu.Unlock()

	// Persist the isolated candidate and its pending fires BEFORE publishing!
	if e.store != nil {
		if err := e.store.CommitEvaluationAtomic(ctx, cand, envelopes, EvaluationSettles{TakenBack: takenBack, Held: goesOn}); err != nil {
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
	if freed > 0 {
		e.collectAgain(sub.Route.SessionID)
	}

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

// staleFires returns the unshown fires of a watch that were captured under
// another visibility. One that a wait holds is being shown and stays.
func (e *Engine) staleFires(ctx context.Context, watchID, fingerprint string) ([]DeliveryEnvelope, error) {
	if e.store == nil {
		return nil, nil
	}
	fires, err := e.store.FiresUnderOtherVisibility(ctx, watchID, fingerprint)
	return slices.DeleteFunc(fires, func(env DeliveryEnvelope) bool {
		return env.Reason == DeliveryTerminal || env.Reason == DeliveryBasisChanged || e.arbiter != nil && !e.arbiter.TakeBack(env.PresentationID)
	}), err
}

// takeBackFires undoes on cand what these fires had settled. It returns the
// fires to delete and the bytes of their rows.
func (e *Engine) takeBackFires(ctx context.Context, cand *Subscription, fires []DeliveryEnvelope) (takenBack []string, freed int64, err error) {
	for _, env := range fires {
		switch env.Reason {
		case DeliverySatisfied:
			cand.Armed = true
		case DeliveryOccurrences:
			if err := loadRetainedRows(ctx, e.retained, &env); err != nil {
				return nil, 0, err
			}
			cand.PendingOccRows = append(cand.PendingOccRows, env.Rows...)
			for _, key := range env.OccurrenceKeys {
				cand.PendingOccRows = append(cand.PendingOccRows, Row{OccurrenceEpoch: key.Epoch, OccurrenceSeq: key.Seq})
			}
		case DeliveryChanged, DeliveryEpochReset, DeliveryOverflow, DeliveryEndOfOutput, DeliveryBasisChanged, DeliveryTerminal:
		}
		takenBack = append(takenBack, env.PresentationID)
		freed += env.RowBytes
	}
	return takenBack, freed, nil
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

// unread returns the bytes of rows that sub's session has not read, and whether
// they had stopped sub from collecting.
func (e *Engine) unread(ctx context.Context, sub *Subscription) (int64, bool, error) {
	if e.store == nil {
		return 0, false, nil
	}
	return e.store.Unread(ctx, sub.Route.SessionID, sub.WatchID)
}

// OccurrencesToRead returns where the next page of an occurrence source in epoch
// begins, and the earlier occurrences that are still owed.
func (s *Subscription) OccurrencesToRead(epoch string) (after int64, owed []int64) {
	if s.OccurrenceEpoch != "" && s.OccurrenceEpoch != epoch {
		return 0, nil
	}
	for _, r := range s.PendingOccRows {
		if r.OccurrenceSeq <= s.ExaminedThrough {
			owed = append(owed, r.OccurrenceSeq)
		}
	}
	return s.ExaminedThrough, owed
}

// fittingRows returns how many of the first rows one fire may hold, at least
// one, and their bytes.
func fittingRows(rows []Row) (n int, size int64) {
	for i, r := range rows {
		more := r.size()
		if i > 0 && size+more > MaxFireBytes {
			return i, size
		}
		size += more
	}
	return len(rows), size
}

// applyOccurrenceEval reports the occurrences after the ones examined already and
// those still owed, which earlier evaluations left over or took back. Of an owed
// one the subscription stores only the key, so its row comes from the snapshot.
func (e *Engine) applyOccurrenceEval(sub *Subscription, snap EvalSnapshot, unread int64) []DeliveryEnvelope {
	owedKeys := make(map[OccurrenceKeyRef]bool, len(sub.PendingOccRows))
	for _, r := range sub.PendingOccRows {
		owedKeys[OccurrenceKeyRef{Epoch: r.OccurrenceEpoch, Seq: r.OccurrenceSeq}] = true
	}
	owed := func(r Row) bool { return owedKeys[OccurrenceKeyRef{Epoch: r.OccurrenceEpoch, Seq: r.OccurrenceSeq}] }
	if snap.OccurrenceEpoch != "" && sub.OccurrenceEpoch != "" && snap.OccurrenceEpoch != sub.OccurrenceEpoch {
		sub.OccurrenceEpoch = snap.OccurrenceEpoch
		sub.ExaminedThrough = 0
		sub.DeliveredThrough = 0
		sub.PendingOccRows = nil
		if snap.LatestOccurrenceSeq > 0 || hasUnexaminedOccRows(snap.Rows, 0) {
			sub.PendingEval = true
		}
		env := e.buildEnvelope(sub, snap, DeliveryEpochReset, nil, nil, nil, nil)
		return []DeliveryEnvelope{env}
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
		return []DeliveryEnvelope{env}
	}

	var newRows []Row
	maxExamined := sub.ExaminedThrough
	for _, r := range snap.Rows {
		if r.OccurrenceSeq > sub.ExaminedThrough || owed(r) {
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

	// What is owed beyond this page stays owed. The rest is told here, or gone.
	sub.PendingOccRows = slices.DeleteFunc(slices.Clone(sub.PendingOccRows), func(r Row) bool {
		return !snap.HasMorePages || r.OccurrenceSeq <= snap.Rows[len(snap.Rows)-1].OccurrenceSeq
	})
	if len(newRows) == 0 {
		if snap.EndOfOutput {
			env := e.buildEnvelope(sub, snap, DeliveryEndOfOutput, nil, nil, nil, nil)
			if !sub.Repeat {
				sub.end(TerminalCompleted)
			}
			return []DeliveryEnvelope{env}
		}
		return nil
	}

	var missed *MissedInstants
	toDeliver := newRows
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

	slices.SortStableFunc(toDeliver, func(a, b Row) int { return cmp.Compare(a.OccurrenceSeq, b.OccurrenceSeq) })

	// Rows that do not fit into one fire come in the next, until the session holds
	// as much unread as it may. What is left then is read again after that.
	var fires []DeliveryEnvelope
	for len(toDeliver) > 0 {
		if sub.Repeat && unread >= MaxUnreadBytes {
			sub.PendingOccRows = append(toDeliver, sub.PendingOccRows...)
			sub.PendingEval = true
			break
		}
		n, size := fittingRows(toDeliver)
		unread += size
		told := toDeliver[:n]
		env := e.buildEnvelope(sub, snap, DeliveryOccurrences, told, nil, nil, nil)
		env.Missed = missed
		sub.DeliveredThrough = max(sub.DeliveredThrough, told[n-1].OccurrenceSeq)
		toDeliver = toDeliver[n:]
		fires = append(fires, env)
		if !sub.Repeat {
			fires[0].OmittedCount = len(toDeliver)
			fires[0].TotalCount += len(toDeliver)
			break
		}
	}
	if !sub.Repeat {
		sub.end(TerminalCompleted)
	}
	return fires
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
