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
			var ee *EvalError
			if errors.As(err, &ee) && ee.Code == EvalErrBudget {
				return nil, nil, &sqlshape.Refusal{Code: "WATCH_QUERY_UNWATCHABLE", Reason: sqlshape.RefusalBudget}, nil
			}
			return nil, nil, &sqlshape.Refusal{Code: "WATCH_QUERY_UNWATCHABLE", Reason: sqlshape.RefusalInvalidSQL}, nil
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

func (e *Engine) evaluateByID(ctx context.Context, watchID string, curStep int64) {
	e.mu.Lock()
	sub, ok := e.subsByID[watchID]
	if !ok || sub.State == StateTerminal || sub.State == StatePaused {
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

	// Causal cycle check (SD21 §12): if all triggering advances carried our own ID, terminate.
	if len(causalSet) > 0 && !hasExternal && slices.Contains(causalSet, sub.WatchID) {
		e.terminateLocked(sub, TerminalFeedsOwnDelivery)
		env := e.buildTerminalEnvelopeLocked(sub, TerminalFeedsOwnDelivery)
		e.mu.Unlock()
		if e.store != nil {
			_ = e.store.CancelAtomic(ctx, sub.WatchID, TerminalFeedsOwnDelivery)
		}
		if e.onDelivery != nil {
			_ = e.onDelivery(env)
		}
		return
	}
	e.mu.Unlock()

	// Visibility or catalog advance requires re-admission (SD21 §11).
	isVisAdvance := visReason != ""
	isCatAdvance := catVer > sub.CatalogVersion
	if isVisAdvance && newRoute != nil {
		sub.Route = *newRoute
		sub.VisibilityGeneration++
	}
	if isCatAdvance {
		sub.CatalogVersion = catVer
	}
	if isVisAdvance || isCatAdvance {
		readmitReq := sub.Request
		readmitReq.ReAdmission = true
		auth, err := e.evaluator.Authorize(ctx, sub.Route, readmitReq)
		if err != nil {
			e.handleSQLError(ctx, sub, curStep)
			return
		}
		analysis, refusal := sqlshape.Analyze(readmitReq, e.catalog, auth)
		if refusal != nil {
			term := TerminalAuthorityLost
			if refusal.Reason == sqlshape.RefusalRelationRemoved {
				term = TerminalRelationRemoved
			}
			e.mu.Lock()
			e.terminateLocked(sub, term)
			env := e.buildTerminalEnvelopeLocked(sub, term)
			e.mu.Unlock()
			if e.store != nil {
				_ = e.store.CancelAtomic(ctx, sub.WatchID, term)
			}
			if e.onDelivery != nil {
				_ = e.onDelivery(env)
			}
			return
		}
		sub.Analysis = analysis
	}

	// Execute evaluation at one read basis.
	snap, err := e.evaluator.Evaluate(ctx, sub.Route, sub)
	e.mu.Lock()
	sub.EvaluationCount++
	e.mu.Unlock()

	if err != nil {
		var ee *EvalError
		if errors.As(err, &ee) && ee.Code == EvalErrBudget {
			// Budget exhaustion is immediate terminal; never retried (SD21 §9).
			e.mu.Lock()
			e.terminateLocked(sub, TerminalBudget)
			env := e.buildTerminalEnvelopeLocked(sub, TerminalBudget)
			e.mu.Unlock()
			if e.store != nil {
				_ = e.store.CancelAtomic(ctx, sub.WatchID, TerminalBudget)
			}
			if e.onDelivery != nil {
				_ = e.onDelivery(env)
			}
			return
		}
		e.handleSQLError(ctx, sub, curStep)
		return
	}

	// Enforce 10,000-row per-evaluation budget (SD21 §9).
	if len(snap.Rows) > MaxEvaluationRows {
		e.mu.Lock()
		e.terminateLocked(sub, TerminalBudget)
		env := e.buildTerminalEnvelopeLocked(sub, TerminalBudget)
		e.mu.Unlock()
		if e.store != nil {
			_ = e.store.CancelAtomic(ctx, sub.WatchID, TerminalBudget)
		}
		if e.onDelivery != nil {
			_ = e.onDelivery(env)
		}
		return
	}

	// Validate basis before committing (SD21 §8).
	valid, vErr := e.evaluator.ValidateBasis(ctx, sub.Route, snap)
	if vErr != nil || !valid {
		e.handleContention(ctx, sub, curStep)
		return
	}

	// Commit rule checks (SD21 §8).
	e.mu.Lock()
	if sub.State == StateTerminal {
		e.mu.Unlock()
		return
	}
	if !snap.Position.AtLeast(sub.Position) {
		// Stale snapshot: discard and re-evaluate.
		sub.PendingEval = true
		e.mu.Unlock()
		return
	}
	somethingChanged := snap.Position.AnyAdvanced(sub.Position) ||
		isVisAdvance ||
		isCatAdvance ||
		snap.Complete != sub.Complete ||
		sub.LastBootID != e.bootID ||
		dueReached ||
		sub.State == StateReconciling ||
		sub.State == StateWaitingForCompleteness ||
		(sub.Analysis.Mode == sqlshape.ModeOccurrence && (snap.HasMorePages || len(sub.PendingOccRows) > 0 || snap.OccurrenceEpoch != sub.OccurrenceEpoch))

	if !somethingChanged {
		e.mu.Unlock()
		return
	}

	// Reset contention & failure counters on valid commit.
	sub.ConsecutiveSQLFailures = 0
	sub.Contended = false
	sub.ContentionRetryIdx = 0
	sub.RetryAfterStep = 0
	sub.LastBootID = e.bootID
	e.evalSeq++
	sub.LastEvalID = e.evalSeq

	// Update due time for clock inputs.
	e.updateDueTime(sub, snap)
	if sub.DueAt != nil && sub.State != StateTerminal {
		e.deadlines.Upsert(watch.KindSubscriptionDue, sub.WatchID, *sub.DueAt)
	} else {
		e.deadlines.Remove(watch.KindSubscriptionDue, sub.WatchID)
	}

	// Handle visibility advance: deliver one basis_changed with new baseline and NO row diff (SD21 §11).
	if isVisAdvance {
		sub.Position = snap.Position.Clone()
		sub.Complete = snap.Complete
		if sub.Analysis.Mode == sqlshape.ModeChange && snap.Complete {
			_ = e.commitChangeBaseline(sub, snap)
		}
		if sub.Analysis.Mode == sqlshape.ModeSatisfied && sub.Armed {
			if rows, holds := satisfiedRows(snap); holds {
				sub.Armed = false
				env, retEntry := e.buildEnvelope(sub, snap, DeliverySatisfied, rows, nil, nil, causalSet)
				if !sub.Repeat {
					e.terminateLocked(sub, TerminalCompleted)
				}
				e.mu.Unlock()
				if e.store != nil {
					if err := e.store.CommitEvaluationAtomic(ctx, sub, retEntry); err != nil {
						return
					}
				}
				if retEntry != nil {
					e.mu.Lock()
					e.retrievals[retEntry.Handle] = retEntry
					e.mu.Unlock()
				}
				_ = e.emitOrPark(ctx, sub, env)
				return
			}
		}
		env, retEntry := e.buildEnvelope(sub, snap, DeliveryBasisChanged, nil, nil, nil, causalSet)
		env.VisibilityReason = visReason
		e.mu.Unlock()
		if e.store != nil {
			if err := e.store.CommitEvaluationAtomic(ctx, sub, retEntry); err != nil {
				return
			}
		}
		_ = e.emitOrPark(ctx, sub, env)
		return
	}

	// Completeness check (SD21 §8).
	if !snap.Complete && len(snap.Branches) == 0 {
		sub.Position = snap.Position.Clone()
		sub.Complete = false
		e.mu.Unlock()
		if e.store != nil {
			_ = e.store.CommitEvaluationAtomic(ctx, sub, nil)
		}
		return
	}
	sub.Position = snap.Position.Clone()
	sub.Complete = snap.Complete
	if sub.State == StateWaitingForCompleteness || sub.State == StateReconciling {
		sub.State = StateArmed
		if sub.Analysis.Mode == sqlshape.ModeChange {
			_ = e.commitChangeBaseline(sub, snap)
			e.mu.Unlock()
			if e.store != nil {
				_ = e.store.CommitEvaluationAtomic(ctx, sub, nil)
			}
			return
		}
	}

	// Mode-specific evaluation & commit.
	var envelopes []DeliveryEnvelope
	var retEntries []*RetrievalEntry
	switch sub.Analysis.Mode {
	case sqlshape.ModeSatisfied:
		rows, holds := satisfiedRows(snap)
		if holds && sub.Armed {
			sub.Armed = false
			env, retEntry := e.buildEnvelope(sub, snap, DeliverySatisfied, rows, nil, nil, causalSet)
			envelopes = append(envelopes, env)
			if retEntry != nil {
				retEntries = append(retEntries, retEntry)
			}
			if !sub.Repeat {
				e.terminateLocked(sub, TerminalCompleted)
			} else if sub.Analysis.HasClockInput {
				sub.AnchorTime = snap.WallClock
				sub.PendingEval = true
			}
		} else if !holds && !sub.Armed && sub.Repeat {
			sub.Armed = true
		}

	case sqlshape.ModeChange:
		env, retEntry, err := e.evalChangeCommitLocked(sub, snap, causalSet)
		if err == nil && env != nil {
			envelopes = append(envelopes, *env)
			if retEntry != nil {
				retEntries = append(retEntries, retEntry)
			}
			if !sub.Repeat {
				e.terminateLocked(sub, TerminalCompleted)
			}
		}

	case sqlshape.ModeOccurrence:
		if env, retEntry := e.applyOccurrenceEval(sub, snap, false); env != nil {
			env.CausalWatchIDs = appendSelfCausal(causalSet, sub.WatchID)
			envelopes = append(envelopes, *env)
			if retEntry != nil {
				retEntries = append(retEntries, retEntry)
			}
		}
		if snap.HasMorePages && sub.State != StateTerminal {
			sub.PendingEval = true
		}
	}
	e.mu.Unlock()

	var firstRet *RetrievalEntry
	if len(retEntries) > 0 {
		firstRet = retEntries[0]
	}
	if e.store != nil {
		if err := e.store.CommitEvaluationAtomic(ctx, sub, firstRet); err != nil {
			// Persistence failed: never emit delivery ahead of durable commit!
			return
		}
	}
	if len(retEntries) > 0 {
		e.mu.Lock()
		for _, r := range retEntries {
			e.retrievals[r.Handle] = r
		}
		e.mu.Unlock()
	}
	for _, env := range envelopes {
		_ = e.emitOrPark(ctx, sub, env)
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

func (e *Engine) handleContention(ctx context.Context, sub *Subscription, curStep int64) {
	e.mu.Lock()
	sub.Contended = true
	if sub.ContentionRetryIdx >= len(RetryScheduleSteps) {
		e.terminateLocked(sub, TerminalUnsettledInputs)
		env := e.buildTerminalEnvelopeLocked(sub, TerminalUnsettledInputs)
		e.mu.Unlock()
		if e.store != nil {
			_ = e.store.CancelAtomic(ctx, sub.WatchID, TerminalUnsettledInputs)
		}
		if e.onDelivery != nil {
			_ = e.onDelivery(env)
		}
		return
	}
	delay := RetryScheduleSteps[sub.ContentionRetryIdx]
	sub.ContentionRetryIdx++
	sub.RetryAfterStep = curStep + int64(delay)
	sub.PendingEval = true
	e.mu.Unlock()
}

func (e *Engine) handleSQLError(ctx context.Context, sub *Subscription, curStep int64) {
	e.mu.Lock()
	sub.ConsecutiveSQLFailures++
	if sub.ConsecutiveSQLFailures >= MaxConsecutiveSQLFail {
		e.terminateLocked(sub, TerminalSQLError)
		env := e.buildTerminalEnvelopeLocked(sub, TerminalSQLError)
		e.mu.Unlock()
		if e.store != nil {
			_ = e.store.CancelAtomic(ctx, sub.WatchID, TerminalSQLError)
		}
		if e.onDelivery != nil {
			_ = e.onDelivery(env)
		}
		return
	}
	idx := sub.ConsecutiveSQLFailures - 1
	if idx >= len(RetryScheduleSteps) {
		idx = len(RetryScheduleSteps) - 1
	}
	sub.RetryAfterStep = curStep + int64(RetryScheduleSteps[idx])
	sub.PendingEval = true
	e.mu.Unlock()
}

func (e *Engine) terminateLocked(sub *Subscription, reason TerminalReason) {
	sub.State = StateTerminal
	sub.Terminal = reason
	sub.PendingEval = false
	e.deadlines.Remove(watch.KindWatchExpiry, sub.WatchID)
	e.deadlines.Remove(watch.KindSubscriptionDue, sub.WatchID)
}

func (e *Engine) buildTerminalEnvelopeLocked(sub *Subscription, reason TerminalReason) DeliveryEnvelope {
	pres := PresentationReference
	if sub.Class == ClassHost {
		pres = PresentationPrimary
	}
	return DeliveryEnvelope{
		Handle:            sub.Handle,
		WatchID:           sub.WatchID,
		StatementHash:     sub.StatementHash,
		Mode:              sub.Analysis.Mode,
		Reason:            DeliveryTerminal,
		TerminalReason:    reason,
		PositionToken:     opaquePositionToken(sub.Position, sub.LastEvalID),
		Complete:          sub.Complete,
		PresentationClass: pres,
		DeliveredAt:       e.clock.Now(),
	}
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
