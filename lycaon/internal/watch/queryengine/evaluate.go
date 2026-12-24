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

func (e *Engine) watchKeyFor(watchID string) ([]byte, error) {
	if e.keyProvider == nil {
		return nil, errors.New("host key provider is nil")
	}
	rootKey, err := e.keyProvider.HostWatchKey()
	if err != nil {
		return nil, err
	}
	return DeriveWatchHMACKey(rootKey, watchID)
}

func (e *Engine) runReconcilingEval(ctx context.Context, sub *Subscription) (*DeliveryEnvelope, *RetrievalEntry, *sqlshape.Refusal, error) {
	// Every candidate snapshot MUST validate before publication (never accept an unvalidated retry).
	const maxRegValidationAttempts = 2
	var snap EvalSnapshot
	validated := false
	for attempt := 0; attempt < maxRegValidationAttempts; attempt++ {
		var err error
		snap, err = e.evaluator.Evaluate(ctx, sub.Route, sub)
		if err != nil {
			if isAuthorityFailure(err) {
				return nil, nil, nil, err
			}
			var ee *EvalError
			if errors.As(err, &ee) && ee.Code == EvalErrBudget {
				return nil, nil, &sqlshape.Refusal{Reason: sqlshape.RefusalBudget}, nil
			}
			return nil, nil, &sqlshape.Refusal{Reason: sqlshape.RefusalInvalidSQL}, nil
		}
		e.mu.Lock()
		sub.EvaluationCount++
		e.mu.Unlock()

		valid, vErr := e.evaluator.ValidateBasis(ctx, sub.Route, snap)
		if vErr != nil {
			return nil, nil, nil, vErr
		}
		if valid {
			validated = true
			break
		}
	}
	if !validated {
		e.mu.Lock()
		sub.State = StateReconciling
		sub.Contended = true
		sub.PendingEval = true
		e.mu.Unlock()
		return nil, nil, nil, nil
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if !snap.Complete && len(snap.Branches) == 0 {
		sub.State = StateWaitingForCompleteness
		sub.Position = snap.Position.Clone()
		sub.Complete = false
		return nil, nil, nil, nil
	}

	sub.Position = snap.Position.Clone()
	sub.Complete = snap.Complete
	sub.State = StateArmed
	e.evalSeq++
	sub.LastEvalID = e.evalSeq
	e.updateDueTime(sub, snap)

	switch sub.Analysis.Mode {
	case sqlshape.ModeChange:
		if err := e.commitChangeBaseline(sub, snap); err != nil {
			return nil, nil, nil, err
		}
		return nil, nil, nil, nil

	case sqlshape.ModeSatisfied:
		rows, holds := satisfiedRows(snap)
		if !holds {
			sub.Armed = true
			return nil, nil, nil, nil
		}
		sub.Armed = false
		env, retEntry := e.buildEnvelope(sub, snap, DeliverySatisfied, rows, nil, nil, nil)
		if !sub.Repeat {
			sub.State = StateTerminal
			sub.Terminal = TerminalCompleted
		}
		return &env, retEntry, nil, nil

	case sqlshape.ModeOccurrence:
		env, retEntry := e.applyOccurrenceEval(sub, snap, true)
		return env, retEntry, nil, nil
	}
	return nil, nil, nil, nil
}

func (e *Engine) evaluateByID(ctx context.Context, watchID string) {
	e.mu.Lock()
	sub, ok := e.subsByID[watchID]
	if !ok || sub.Registering || sub.State == StateTerminal || sub.State == StatePaused {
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
		if reason, ended := definitionsLost(auth); ended {
			committed = e.terminateWithNotice(ctx, sub, reason)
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
		if errors.As(err, &ee) {
			if reason, final := ee.terminal(); final {
				committed = e.terminateWithNotice(ctx, sub, reason)
				return
			}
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
	var retEntries []*RetrievalEntry
	cand.PendingEval = false

	switch {
	case isVisAdvance:
		cand.Position = snap.Position.Clone()
		cand.Complete = snap.Complete
		if cand.Analysis.Mode == sqlshape.ModeChange && snap.Complete {
			if bErr := e.commitChangeBaseline(cand, snap); bErr != nil {
				e.mu.Unlock()
				return
			}
		}
		if cand.Analysis.Mode == sqlshape.ModeSatisfied && cand.Armed {
			if rows, holds := satisfiedRows(snap); holds {
				cand.Armed = false
				env, retEntry := e.buildEnvelope(cand, snap, DeliverySatisfied, rows, nil, nil, causalSet)
				envelopes = append(envelopes, env)
				if retEntry != nil {
					retEntries = append(retEntries, retEntry)
				}
				if !cand.Repeat {
					cand.State = StateTerminal
					cand.Terminal = TerminalCompleted
				}
				break
			}
		}
		env, retEntry := e.buildEnvelope(cand, snap, DeliveryBasisChanged, nil, nil, nil, causalSet)
		env.VisibilityReason = visReason
		envelopes = append(envelopes, env)
		if retEntry != nil {
			retEntries = append(retEntries, retEntry)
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
				if bErr := e.commitChangeBaseline(cand, snap); bErr != nil {
					e.mu.Unlock()
					return
				}
				break
			}
		}
		switch cand.Analysis.Mode {
		case sqlshape.ModeSatisfied:
			rows, holds := satisfiedRows(snap)
			if holds && cand.Armed {
				cand.Armed = false
				env, retEntry := e.buildEnvelope(cand, snap, DeliverySatisfied, rows, nil, nil, causalSet)
				envelopes = append(envelopes, env)
				if retEntry != nil {
					retEntries = append(retEntries, retEntry)
				}
				if !cand.Repeat {
					cand.State = StateTerminal
					cand.Terminal = TerminalCompleted
				} else if cand.Analysis.HasClockInput {
					cand.AnchorTime = snap.WallClock
					cand.PendingEval = true
				}
			} else if !holds && !cand.Armed && cand.Repeat {
				cand.Armed = true
			}

		case sqlshape.ModeChange:
			env, retEntry, cErr := e.evalChangeCommitLocked(cand, snap, causalSet)
			if cErr != nil {
				// Defer restores full pending facts; baseline & position stay untouched.
				e.mu.Unlock()
				return
			}
			if env != nil {
				envelopes = append(envelopes, *env)
				if retEntry != nil {
					retEntries = append(retEntries, retEntry)
				}
				if !cand.Repeat {
					cand.State = StateTerminal
					cand.Terminal = TerminalCompleted
				}
			}

		case sqlshape.ModeOccurrence:
			if env, retEntry := e.applyOccurrenceEval(cand, snap, false); env != nil {
				env.CausalWatchIDs = appendSelfCausal(causalSet, cand.WatchID)
				envelopes = append(envelopes, *env)
				if retEntry != nil {
					retEntries = append(retEntries, retEntry)
				}
			}
			if snap.HasMorePages && cand.State != StateTerminal {
				cand.PendingEval = true
			}
		}
	}
	e.mu.Unlock()

	// Persist isolated candidate + retrieval + actual pending delivery envelopes BEFORE publishing!
	var firstRet *RetrievalEntry
	if len(retEntries) > 0 {
		firstRet = retEntries[0]
	}
	if e.store != nil {
		if err := e.store.CommitEvaluationAtomic(ctx, cand, firstRet, envelopes); err != nil {
			if errors.Is(err, ErrSubscriptionTerminal) {
				// Durable row was already canceled/terminated; sync live state and emit nothing.
				committed = true
				e.mu.Lock()
				e.terminateLocked(sub, TerminalCanceled)
				e.mu.Unlock()
				return
			}
			// Persistence failed: live sub stays untouched; defer restores FULL pending facts!
			return
		}
	}
	committed = true

	// Guard against concurrent cancellation before publishing persisted candidate to memory.
	e.mu.Lock()
	if sub.State == StateTerminal {
		e.mu.Unlock()
		return
	}
	sub.applyCandidateCommit(cand)
	for _, r := range retEntries {
		e.retrievals[r.Handle] = r
	}
	if sub.DueAt != nil && sub.State != StateTerminal {
		e.deadlines.Upsert(watch.KindSubscriptionDue, sub.WatchID, *sub.DueAt)
	} else {
		e.deadlines.Remove(watch.KindSubscriptionDue, sub.WatchID)
	}
	if sub.State == StateTerminal {
		e.deadlines.Remove(watch.KindWatchExpiry, sub.WatchID)
		e.deadlines.Remove(watch.KindSubscriptionDue, sub.WatchID)
	}
	e.mu.Unlock()

	for _, env := range envelopes {
		e.deliverOrRetry(ctx, sub, env)
	}
}

func (e *Engine) commitChangeBaseline(sub *Subscription, snap EvalSnapshot) error {
	key, err := e.watchKeyFor(sub.WatchID)
	if err != nil {
		return err
	}
	if len(sub.Analysis.KeyColumns) > 0 {
		indices := resolveKeyIndices(snap.Columns, sub.Analysis.KeyColumns)
		km, _ := BuildKeyedMap(key, snap.Rows, indices, sub.Analysis.KeyDisclosure)
		sub.Keyed = km
	} else {
		ms := BuildRowMultiset(key, snap.Rows)
		sub.Multiset = ms
		sub.ResultDigest = ResultDigest(snap.Columns, ms)
	}
	return nil
}

func (e *Engine) evalChangeCommitLocked(sub *Subscription, snap EvalSnapshot, causalSet []string) (*DeliveryEnvelope, *RetrievalEntry, error) {
	key, err := e.watchKeyFor(sub.WatchID)
	if err != nil {
		return nil, nil, err
	}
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
		return nil, nil, nil
	}
	env, retEntry := e.buildEnvelope(sub, snap, DeliveryChanged, deliveredRows, &desc, nil, causalSet)
	return &env, retEntry, nil
}

func (e *Engine) applyOccurrenceEval(sub *Subscription, snap EvalSnapshot, isRegistration bool) (*DeliveryEnvelope, *RetrievalEntry) {
	if snap.OccurrenceEpoch != "" && sub.OccurrenceEpoch != "" && snap.OccurrenceEpoch != sub.OccurrenceEpoch {
		sub.OccurrenceEpoch = snap.OccurrenceEpoch
		sub.ExaminedThrough = 0
		sub.DeliveredThrough = 0
		sub.PendingOccRows = nil
		if snap.LatestOccurrenceSeq > 0 || hasUnexaminedOccRows(snap.Rows, 0) {
			sub.PendingEval = true
		}
		env, retEntry := e.buildEnvelope(sub, snap, DeliveryEpochReset, nil, nil, nil, nil)
		return &env, retEntry
	}
	if sub.OccurrenceEpoch == "" && snap.OccurrenceEpoch != "" {
		sub.OccurrenceEpoch = snap.OccurrenceEpoch
	}

	if snap.OldestRetainedSeq > 0 && snap.OldestRetainedSeq > sub.ExaminedThrough+1 {
		gapFirst := sub.ExaminedThrough + 1
		gapLast := snap.OldestRetainedSeq - 1
		sub.Counts.SourceRowsEvicted += gapLast - gapFirst + 1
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
		env, retEntry := e.buildEnvelope(sub, snap, DeliveryOverflow, nil, nil, overflow, nil)
		return &env, retEntry
	}

	var newRows []Row
	maxExamined := sub.ExaminedThrough
	for _, r := range snap.Rows {
		if r.OccurrenceSeq > sub.ExaminedThrough {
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
			env, retEntry := e.buildEnvelope(sub, snap, DeliveryEndOfOutput, nil, nil, nil, nil)
			if !sub.Repeat {
				e.terminateLocked(sub, TerminalCompleted)
			}
			return &env, retEntry
		}
		return nil, nil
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

	env, retEntry := e.buildEnvelope(sub, snap, DeliveryOccurrences, toDeliver, nil, nil, nil)
	env.Missed = missed
	if !sub.Repeat && !snap.HasMorePages && !isRegistration {
		e.terminateLocked(sub, TerminalCompleted)
	}
	if !sub.Repeat && !snap.HasMorePages && isRegistration {
		e.terminateLocked(sub, TerminalCompleted)
	}
	return &env, retEntry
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
	e.mu.Lock()
	if sub.State == StateTerminal {
		e.mu.Unlock()
		return true
	}
	notice := e.buildOwedTerminalNotice(sub, reason)
	e.mu.Unlock()

	if e.store != nil {
		if err := e.store.CancelWithNoticeAtomic(ctx, sub.WatchID, reason, &notice); err != nil {
			return false
		}
	}

	e.mu.Lock()
	if sub.State == StateTerminal {
		e.mu.Unlock()
		return true
	}
	e.terminateLocked(sub, reason)
	released := e.releaseSubscriptionPinsLocked(sub)
	projectID := sub.Route.ProjectID
	e.mu.Unlock()

	if released > 0 {
		e.drainParkedDeliveries(ctx, projectID)
	}
	e.deliverOrRetry(ctx, sub, notice)
	return true
}

// terminal reports whether another try cannot answer the statement, and why.
func (e *EvalError) terminal() (TerminalReason, bool) {
	switch e.Code {
	case EvalErrBudget:
		return TerminalBudget, true
	case EvalErrRelationRemoved:
		return TerminalRelationRemoved, true
	case EvalErrDefinitionChanged:
		return TerminalDefinitionChanged, true
	}
	return "", false
}

// definitionsLost reports whether a saved object of an admitted statement is
// gone or was redefined. The statement would then ask something else.
func definitionsLost(facts sqlshape.AuthorizerFacts) (TerminalReason, bool) {
	switch {
	case len(facts.Removed) > 0:
		return TerminalRelationRemoved, true
	case len(facts.Redefined) > 0:
		return TerminalDefinitionChanged, true
	}
	return "", false
}

func isAuthorityFailure(err error) bool {
	return errors.Is(err, ErrAuthorityOutage) || errors.Is(err, ErrAuthorityRevoked)
}

// handleAuthorityFailure ends a watch whose authority is gone and keeps one
// that only lost its sources for now. An outage counts neither as contention
// nor as an SQL failure, so it never ends a valid watch.
func (e *Engine) handleAuthorityFailure(ctx context.Context, sub *Subscription, err error) bool {
	if errors.Is(err, ErrAuthorityRevoked) {
		return e.terminateWithNotice(ctx, sub, TerminalAuthorityLost)
	}
	e.mu.Lock()
	sub.RetryAt = e.clock.Now().Add(retryDelays[len(retryDelays)-1])
	e.mu.Unlock()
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
	sub.State = StateTerminal
	sub.Terminal = reason
	sub.PendingEval = false
	e.deadlines.Remove(watch.KindWatchExpiry, sub.WatchID)
	e.deadlines.Remove(watch.KindSubscriptionDue, sub.WatchID)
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
