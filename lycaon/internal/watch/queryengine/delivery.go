package queryengine

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

// ReadRetrievalHandle retrieves omitted rows for handle after requiring
// positive caller identity, verifying ownership, and rechecking effective
// authority via SourceEvaluator.Authorize. Missing, foreign, or revoked
// callers receive ErrEvidenceExpired without consuming the entry, preserving
// the rightful reader's claim where still authorized.
func (e *Engine) ReadRetrievalHandle(ctx context.Context, handle string, caller RouteContext) ([]Row, error) {
	// Positive caller identity is mandatory (never accept empty session or owner).
	if caller.SessionID == "" || caller.OwnerID == "" {
		return nil, ErrEvidenceExpired
	}

	e.mu.Lock()
	entry, ok := e.retrievals[handle]
	if !ok || entry.Consumed {
		e.mu.Unlock()
		return nil, ErrEvidenceExpired
	}
	if !e.clock.Now().Before(entry.ExpiresAt) {
		e.expireRetrievalLocked(entry)
		projectID := entry.ProjectID
		e.mu.Unlock()
		if e.store != nil {
			_ = e.store.MarkRetrievalConsumed(ctx, handle)
		}
		e.drainParkedDeliveries(projectID)
		return nil, ErrEvidenceExpired
	}
	if !entry.Persistable && entry.BootID != e.bootID {
		e.expireRetrievalLocked(entry)
		projectID := entry.ProjectID
		e.mu.Unlock()
		if e.store != nil {
			_ = e.store.MarkRetrievalConsumed(ctx, handle)
		}
		e.drainParkedDeliveries(projectID)
		return nil, ErrEvidenceExpired
	}
	// Ownership check: foreign session or foreign owner discloses nothing and does NOT consume.
	if entry.SessionID != caller.SessionID || entry.OwnerID != caller.OwnerID {
		e.mu.Unlock()
		return nil, ErrEvidenceExpired
	}
	sub := e.subsByID[entry.WatchID]
	e.mu.Unlock()

	// Recheck effective authority against the caller's current route before disclosing rows.
	if sub != nil && e.evaluator != nil {
		auth, err := e.evaluator.Authorize(ctx, caller, sub.Request)
		if err != nil || !auth.Compiled || len(auth.Withheld) > 0 || len(auth.Removed) > 0 {
			return nil, ErrEvidenceExpired
		}
		if _, ref := sqlshape.Analyze(sub.Request, e.catalog, auth); ref != nil {
			return nil, ErrEvidenceExpired
		}
	}

	// Authorized: consume atomically and release pins.
	e.mu.Lock()
	entry, ok = e.retrievals[handle]
	if !ok || entry.Consumed {
		e.mu.Unlock()
		return nil, ErrEvidenceExpired
	}
	rows := slices.Clone(entry.Rows)
	entry.Consumed = true
	released := entry.PinnedCount
	entry.PinnedCount = 0
	if released > 0 {
		e.projectPins[entry.ProjectID] -= released
		if e.projectPins[entry.ProjectID] < 0 {
			e.projectPins[entry.ProjectID] = 0
		}
		if s, exists := e.subsByID[entry.WatchID]; exists {
			s.PinnedCount -= released
			if s.PinnedCount < 0 {
				s.PinnedCount = 0
			}
		}
	}
	projectID := entry.ProjectID
	e.mu.Unlock()

	if e.store != nil {
		_ = e.store.MarkRetrievalConsumed(ctx, handle)
		if sub != nil {
			_ = e.store.SaveSubscription(ctx, sub)
		}
	}
	if released > 0 {
		e.drainParkedDeliveries(projectID)
	}
	return rows, nil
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
	presID := fmt.Sprintf("pres_%s_%d", sub.WatchID, sub.LastEvalID)
	sub.PresentationReservedID = presID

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
		PresentationID:    presID,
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
		entry := &RetrievalEntry{
			Handle:                rh,
			WatchID:               sub.WatchID,
			ProjectID:             sub.Route.ProjectID,
			SessionID:             sub.Route.SessionID,
			OwnerID:               sub.Route.OwnerID,
			Role:                  sub.Route.Role,
			VisibilityFingerprint: sub.Route.VisibilityFingerprint,
			Persistable:           persistable,
			BootID:                e.bootID,
			Rows:                  omittedRows,
			PinnedCount:           pinned,
			ExpiresAt:             e.clock.Now().Add(DefaultHandleLifetime),
		}
		e.retrievals[rh] = entry
		if e.store != nil {
			_ = e.store.SaveRetrieval(context.Background(), entry)
		}
	}
	return env
}

// emitOrPark delivers env immediately unless the project's occurrence pin quota
// is exceeded, in which case it parks the delivery without blocking evaluation.
func (e *Engine) emitOrPark(ctx context.Context, sub *Subscription, env DeliveryEnvelope) {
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
	// Mark presentation committed after delivery callback succeeds.
	if env.PresentationID != "" {
		e.mu.Lock()
		sub.PresentationCommittedID = env.PresentationID
		e.mu.Unlock()
		if e.store != nil {
			_ = e.store.SaveSubscription(ctx, sub)
		}
	}
}

// drainParkedDeliveries releases parked deliveries in FIFO order when pins are
// freed without raising a source advance or running any extra evaluation.
func (e *Engine) drainParkedDeliveries(projectID string) {
	type item struct {
		sub *Subscription
		env DeliveryEnvelope
	}
	var ready []item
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
			ready = append(ready, item{sub: sub, env: env})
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

	for _, it := range ready {
		if e.onDelivery != nil {
			e.onDelivery(it.env)
		}
		if it.env.PresentationID != "" {
			e.mu.Lock()
			it.sub.PresentationCommittedID = it.env.PresentationID
			e.mu.Unlock()
			if e.store != nil {
				_ = e.store.SaveSubscription(context.Background(), it.sub)
			}
		}
	}
}

func (e *Engine) expireRetrievalLocked(entry *RetrievalEntry) {
	entry.Consumed = true
	if entry.PinnedCount > 0 {
		e.projectPins[entry.ProjectID] -= entry.PinnedCount
		if e.projectPins[entry.ProjectID] < 0 {
			e.projectPins[entry.ProjectID] = 0
		}
		if sub, ok := e.subsByID[entry.WatchID]; ok {
			sub.PinnedCount -= entry.PinnedCount
			if sub.PinnedCount < 0 {
				sub.PinnedCount = 0
			}
		}
		entry.PinnedCount = 0
	}
}

func (e *Engine) releaseSubscriptionPinsLocked(sub *Subscription) int {
	released := sub.PinnedCount
	sub.PinnedCount = 0
	for _, entry := range e.retrievals {
		if entry.WatchID == sub.WatchID && !entry.Consumed {
			entry.Consumed = true
			entry.PinnedCount = 0
		}
	}
	if released > 0 {
		e.projectPins[sub.Route.ProjectID] -= released
		if e.projectPins[sub.Route.ProjectID] < 0 {
			e.projectPins[sub.Route.ProjectID] = 0
		}
	}
	return released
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
