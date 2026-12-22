package queryengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

func (e *Engine) runReconcilingEval(ctx context.Context, sub *Subscription) (*DeliveryEnvelope, *sqlshape.Refusal, error) {
	snap, err := e.evaluator.Evaluate(ctx, sub.Route, sub)
	if err != nil {
		var ee *EvalError
		if errors.As(err, &ee) && ee.Code == EvalErrBudget {
			return nil, &sqlshape.Refusal{Code: "WATCH_QUERY_UNWATCHABLE", Reason: sqlshape.RefusalBudget, Detail: ee.Error()}, nil
		}
		return nil, &sqlshape.Refusal{Code: "WATCH_QUERY_UNWATCHABLE", Reason: sqlshape.RefusalInvalidSQL, Detail: err.Error()}, nil
	}
	sub.EvaluationCount++

	valid, err := e.evaluator.ValidateBasis(ctx, sub.Route, snap)
	if err != nil {
		return nil, nil, err
	}
	if !valid {
		// Retry once during registration.
		snap, err = e.evaluator.Evaluate(ctx, sub.Route, sub)
		if err != nil {
			return nil, &sqlshape.Refusal{Code: "WATCH_QUERY_UNWATCHABLE", Reason: sqlshape.RefusalInvalidSQL, Detail: err.Error()}, nil
		}
		sub.EvaluationCount++
	}

	if !snap.Complete && len(snap.Branches) == 0 {
		sub.State = StateWaitingForCompleteness
		sub.Position = snap.Position.Clone()
		sub.Complete = false
		return nil, nil, nil
	}

	sub.Position = snap.Position.Clone()
	sub.Complete = snap.Complete
	sub.State = StateArmed
	e.updateDueTime(sub, snap)

	switch sub.Analysis.Mode {
	case sqlshape.ModeChange:
		// Registration sets the baseline; change mode NEVER fires on registration (SD21 §5).
		if err := e.commitChangeBaseline(sub, snap); err != nil {
			return nil, nil, err
		}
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
			sub.State = StateTerminal
			sub.Terminal = TerminalCompleted
		}
		return &env, nil, nil

	case sqlshape.ModeOccurrence:
		return e.applyOccurrenceEval(sub, snap, true), nil, nil
	}
	return nil, nil, nil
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
		if e.onDelivery != nil {
			e.onDelivery(env)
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
			e.handleSQLError(sub, curStep)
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
			if e.onDelivery != nil {
				e.onDelivery(env)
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
			if e.onDelivery != nil {
				e.onDelivery(env)
			}
			return
		}
		e.handleSQLError(sub, curStep)
		return
	}

	// Enforce 10,000-row per-evaluation budget (SD21 §9).
	if len(snap.Rows) > MaxEvaluationRows {
		e.mu.Lock()
		e.terminateLocked(sub, TerminalBudget)
		env := e.buildTerminalEnvelopeLocked(sub, TerminalBudget)
		e.mu.Unlock()
		if e.onDelivery != nil {
			e.onDelivery(env)
		}
		return
	}

	// Validate basis before committing (SD21 §8).
	valid, vErr := e.evaluator.ValidateBasis(ctx, sub.Route, snap)
	if vErr != nil || !valid {
		e.handleContention(sub, curStep)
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
				env := e.buildEnvelope(sub, snap, DeliverySatisfied, rows, nil, nil, causalSet)
				if !sub.Repeat {
					e.terminateLocked(sub, TerminalCompleted)
				}
				e.mu.Unlock()
				e.emitOrPark(sub, env)
				return
			}
		}
		env := e.buildEnvelope(sub, snap, DeliveryBasisChanged, nil, nil, nil, causalSet)
		env.VisibilityReason = visReason
		e.mu.Unlock()
		e.emitOrPark(sub, env)
		return
	}

	// Completeness check (SD21 §8).
	if !snap.Complete && len(snap.Branches) == 0 {
		sub.Position = snap.Position.Clone()
		sub.Complete = false
		e.mu.Unlock()
		return
	}
	sub.Position = snap.Position.Clone()
	sub.Complete = snap.Complete
	if sub.State == StateWaitingForCompleteness {
		sub.State = StateArmed
		if sub.Analysis.Mode == sqlshape.ModeChange {
			_ = e.commitChangeBaseline(sub, snap)
			e.mu.Unlock()
			return
		}
	}

	// Mode-specific evaluation & commit.
	var envelopes []DeliveryEnvelope
	switch sub.Analysis.Mode {
	case sqlshape.ModeSatisfied:
		rows, holds := satisfiedRows(snap)
		if holds && sub.Armed {
			sub.Armed = false
			env := e.buildEnvelope(sub, snap, DeliverySatisfied, rows, nil, nil, causalSet)
			envelopes = append(envelopes, env)
			if !sub.Repeat {
				e.terminateLocked(sub, TerminalCompleted)
			} else if sub.Analysis.HasClockInput {
				// SD21 §8: elapsed fire resets anchor and schedules immediate re-arm eval.
				sub.AnchorTime = snap.WallClock
				sub.PendingEval = true
			}
		} else if !holds && !sub.Armed && sub.Repeat {
			// Re-arm on empty committed result (SD21 §5).
			sub.Armed = true
		}

	case sqlshape.ModeChange:
		env, err := e.evalChangeCommitLocked(sub, snap, causalSet)
		if err == nil && env != nil {
			envelopes = append(envelopes, *env)
			if !sub.Repeat {
				e.terminateLocked(sub, TerminalCompleted)
			}
		}

	case sqlshape.ModeOccurrence:
		if env := e.applyOccurrenceEval(sub, snap, false); env != nil {
			env.CausalWatchIDs = appendSelfCausal(causalSet, sub.WatchID)
			envelopes = append(envelopes, *env)
		}
		if snap.HasMorePages && sub.State != StateTerminal {
			sub.PendingEval = true
		}
	}
	e.mu.Unlock()

	for _, env := range envelopes {
		e.emitOrPark(sub, env)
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

func (e *Engine) evalChangeCommitLocked(sub *Subscription, snap EvalSnapshot, causalSet []string) (*DeliveryEnvelope, error) {
	key, err := e.watchKeyFor(sub.WatchID)
	if err != nil {
		return nil, err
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
		// SD21 §5: Every complete committed evaluation becomes the new baseline, whether or not it fired.
		sub.Keyed = curr
	} else {
		curr := BuildRowMultiset(key, snap.Rows)
		desc = DiffMultiset(sub.Multiset, curr)
		// Always advance baseline on complete evaluation.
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
		return nil, nil
	}
	env := e.buildEnvelope(sub, snap, DeliveryChanged, deliveredRows, &desc, nil, causalSet)
	return &env, nil
}

func (e *Engine) applyOccurrenceEval(sub *Subscription, snap EvalSnapshot, isRegistration bool) *DeliveryEnvelope {
	// Epoch reset detection by equality, NEVER by ordering (SD21 §3).
	if snap.OccurrenceEpoch != "" && sub.OccurrenceEpoch != "" && snap.OccurrenceEpoch != sub.OccurrenceEpoch {
		sub.OccurrenceEpoch = snap.OccurrenceEpoch
		sub.ExaminedThrough = 0
		sub.DeliveredThrough = 0
		env := e.buildEnvelope(sub, snap, DeliveryEpochReset, nil, nil, nil, nil)
		return &env
	}
	if sub.OccurrenceEpoch == "" && snap.OccurrenceEpoch != "" {
		sub.OccurrenceEpoch = snap.OccurrenceEpoch
	}

	// Overflow detection: unexamined rows evicted before examination (SD21 §13).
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
		env := e.buildEnvelope(sub, snap, DeliveryOverflow, nil, nil, overflow, nil)
		return &env
	}

	// Collect eligible rows above ExaminedThrough (up to OccurrencePageSize).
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
		// Advance examined_through even when selective predicate matched 0 rows (A21).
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
				e.terminateLocked(sub, TerminalCompleted)
			}
			return &env
		}
		return nil
	}

	// Coalesce newest for clock occurrence relations like calendar (SD21 §8).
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
	if !sub.Repeat && !snap.HasMorePages && !isRegistration {
		e.terminateLocked(sub, TerminalCompleted)
	}
	if !sub.Repeat && !snap.HasMorePages && isRegistration {
		e.terminateLocked(sub, TerminalCompleted)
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

func (e *Engine) handleContention(sub *Subscription, curStep int64) {
	e.mu.Lock()
	sub.Contended = true
	if sub.ContentionRetryIdx >= len(RetryScheduleSteps) {
		e.terminateLocked(sub, TerminalUnsettledInputs)
		env := e.buildTerminalEnvelopeLocked(sub, TerminalUnsettledInputs)
		e.mu.Unlock()
		if e.onDelivery != nil {
			e.onDelivery(env)
		}
		return
	}
	delay := RetryScheduleSteps[sub.ContentionRetryIdx]
	sub.ContentionRetryIdx++
	sub.RetryAfterStep = curStep + int64(delay)
	sub.PendingEval = true
	e.mu.Unlock()
}

func (e *Engine) handleSQLError(sub *Subscription, curStep int64) {
	e.mu.Lock()
	sub.ConsecutiveSQLFailures++
	if sub.ConsecutiveSQLFailures >= MaxConsecutiveSQLFail {
		e.terminateLocked(sub, TerminalSQLError)
		env := e.buildTerminalEnvelopeLocked(sub, TerminalSQLError)
		e.mu.Unlock()
		if e.onDelivery != nil {
			e.onDelivery(env)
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

func (e *Engine) buildEnvelope(
	sub *Subscription,
	snap EvalSnapshot,
	reason DeliveryReason,
	rows []Row,
	change *ChangeDescription,
	overflow *OverflowNotice,
	causalSet []string,
) DeliveryEnvelope {
	pres := PresentationReference
	if sub.Class == ClassHost {
		pres = PresentationPrimary
	}
	inlineRows, omittedRows := splitInlineRows(rows, MaxInlineBytes)
	untrusted := false
	persistable := true
	for _, r := range rows {
		if r.Untrusted {
			untrusted = true
		}
		if !r.Persistable {
			persistable = false
		}
	}
	env := DeliveryEnvelope{
		Handle:            sub.Handle,
		WatchID:           sub.WatchID,
		StatementHash:     sub.StatementHash,
		Mode:              sub.Analysis.Mode,
		Reason:            reason,
		PositionToken:     opaquePositionToken(snap.Position, sub.LastEvalID),
		Complete:          snap.Complete,
		TotalCount:        len(rows),
		DeliveredCount:    len(inlineRows),
		OmittedCount:      len(omittedRows),
		Change:            change,
		Overflow:          overflow,
		Rows:              inlineRows,
		Untrusted:         untrusted,
		PresentationClass: pres,
		CausalWatchIDs:    appendSelfCausal(causalSet, sub.WatchID),
		DeliveredAt:       e.clock.Now(),
	}

	if len(omittedRows) > 0 {
		e.handleSeq++
		rh := fmt.Sprintf("ret_%s_%d", sub.WatchID, e.handleSeq)
		env.RetrievalHandle = rh
		pinned := 0
		if sub.Analysis.Mode == sqlshape.ModeOccurrence {
			pinned = len(omittedRows)
		}
		e.retrievals[rh] = &RetrievalEntry{
			Handle:      rh,
			WatchID:     sub.WatchID,
			ProjectID:   sub.Route.ProjectID,
			SessionID:   sub.Route.SessionID,
			Persistable: persistable,
			BootID:      e.bootID,
			Rows:        omittedRows,
			PinnedCount: pinned,
			ExpiresAt:   e.clock.Now().Add(DefaultHandleLifetime),
		}
	}
	return env
}

// emitOrPark delivers env immediately unless the project's occurrence pin quota
// is exceeded, in which case it parks the delivery without blocking evaluation (SD21 §13).
func (e *Engine) emitOrPark(sub *Subscription, env DeliveryEnvelope) {
	e.mu.Lock()
	if env.RetrievalHandle != "" {
		if entry, ok := e.retrievals[env.RetrievalHandle]; ok && entry.PinnedCount > 0 {
			proj := sub.Route.ProjectID
			if e.projectPins[proj]+entry.PinnedCount > e.pinQuota {
				sub.DeliveryParked = true
				sub.ParkedEnvelopes = append(sub.ParkedEnvelopes, env)
				if !slices.Contains(e.parkedQueue[proj], sub.WatchID) {
					e.parkedQueue[proj] = append(e.parkedQueue[proj], sub.WatchID)
				}
				e.mu.Unlock()
				return
			}
			e.projectPins[proj] += entry.PinnedCount
			sub.PinnedCount += entry.PinnedCount
		}
	}
	e.mu.Unlock()

	if e.onDelivery != nil {
		e.onDelivery(env)
	}
}

// drainParkedDeliveries releases parked deliveries in FIFO order when pins are
// freed — without raising a source advance or running any extra evaluation (SD21 §13).
func (e *Engine) drainParkedDeliveries(projectID string) {
	var ready []DeliveryEnvelope
	e.mu.Lock()
	queue := e.parkedQueue[projectID]
	var remaining []string
	for _, watchID := range queue {
		sub := e.subsByID[watchID]
		if sub == nil || sub.State == StateTerminal {
			continue
		}
		var stillParked []DeliveryEnvelope
		for _, env := range sub.ParkedEnvelopes {
			needed := 0
			if env.RetrievalHandle != "" {
				if entry, ok := e.retrievals[env.RetrievalHandle]; ok {
					needed = entry.PinnedCount
				}
			}
			if needed > 0 && e.projectPins[projectID]+needed > e.pinQuota {
				stillParked = append(stillParked, env)
				continue
			}
			if needed > 0 {
				e.projectPins[projectID] += needed
				sub.PinnedCount += needed
			}
			ready = append(ready, env)
		}
		sub.ParkedEnvelopes = stillParked
		if len(stillParked) > 0 {
			remaining = append(remaining, watchID)
		} else {
			sub.DeliveryParked = false
		}
	}
	e.parkedQueue[projectID] = remaining
	e.mu.Unlock()

	for _, env := range ready {
		if e.onDelivery != nil {
			e.onDelivery(env)
		}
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
	// Per-branch completeness for UNION / UNION ALL in satisfied mode (SD21 §8).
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

func splitInlineRows(rows []Row, limitBytes int) (inline, omitted []Row) {
	used := 0
	for i, r := range rows {
		b, _ := json.Marshal(r.Values)
		if used+len(b) > limitBytes && i > 0 {
			return rows[:i], rows[i:]
		}
		used += len(b)
	}
	return rows, nil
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
