package queryengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/sqlshape"
)

// ErrAuthorityUnavailable is returned when durable restore or retrieval lacks
// an authoritative evaluator or catalog binding (fail closed).
var ErrAuthorityUnavailable = errors.New("authoritative evaluator or catalog binding unavailable")

// ReadRetrievalHandle retrieves omitted rows for handle after requiring:
//   - authoritative evaluator and catalog bindings (fail closed if missing),
//   - positive caller identity (non-empty SessionID and OwnerID),
//   - live owning subscription (orphan handles fail closed),
//   - matching ownership and visibility fingerprint (stale route fails closed),
//   - rechecked effective authority via Authorize + Analyze, and
//   - atomic durable consumption BEFORE disclosing rows.
//
// Missing, foreign, stale, orphan, or revoked callers receive ErrEvidenceExpired
// without consuming the entry, preserving the rightful reader's claim.
func (e *Engine) ReadRetrievalHandle(ctx context.Context, handle string, caller RouteContext) ([]Row, error) {
	if e.evaluator == nil || e.catalog == nil {
		return nil, ErrEvidenceExpired
	}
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
		watchID := entry.WatchID
		var newPins int
		if s, exists := e.subsByID[watchID]; exists {
			newPins = s.PinnedCount
		}
		projectID := entry.ProjectID
		e.mu.Unlock()
		if e.store != nil {
			_ = e.store.ConsumeRetrievalAtomic(ctx, handle, watchID, newPins)
		}
		e.drainParkedDeliveries(ctx, projectID)
		return nil, ErrEvidenceExpired
	}
	if !entry.Persistable && entry.BootID != e.bootID {
		e.expireRetrievalLocked(entry)
		watchID := entry.WatchID
		var newPins int
		if s, exists := e.subsByID[watchID]; exists {
			newPins = s.PinnedCount
		}
		projectID := entry.ProjectID
		e.mu.Unlock()
		if e.store != nil {
			_ = e.store.ConsumeRetrievalAtomic(ctx, handle, watchID, newPins)
		}
		e.drainParkedDeliveries(ctx, projectID)
		return nil, ErrEvidenceExpired
	}
	// Ownership and route freshness check: foreign or stale caller discloses nothing and does NOT consume.
	if entry.SessionID != caller.SessionID || entry.OwnerID != caller.OwnerID || entry.VisibilityFingerprint != caller.VisibilityFingerprint {
		e.mu.Unlock()
		return nil, ErrEvidenceExpired
	}
	// Fail closed on orphan handles or revoked/canceled owners; completed
	// one-shot owners may still serve their unconsumed retrieval handle.
	sub, hasSub := e.subsByID[entry.WatchID]
	if !hasSub || sub == nil || (sub.State == StateTerminal && sub.Terminal != TerminalCompleted) {
		e.mu.Unlock()
		return nil, ErrEvidenceExpired
	}
	subReq := sub.Request
	e.mu.Unlock()

	// Recheck effective authority against the caller's current route before disclosing rows.
	auth, err := e.evaluator.Authorize(ctx, caller, subReq)
	if err != nil || !auth.Compiled || len(auth.Withheld) > 0 || len(auth.Removed) > 0 {
		return nil, ErrEvidenceExpired
	}
	if _, ref := sqlshape.Analyze(subReq, e.catalog, auth); ref != nil {
		return nil, ErrEvidenceExpired
	}

	// Compute post-consumption pin count and persist consumption atomically BEFORE disclosing rows.
	e.mu.Lock()
	entry, ok = e.retrievals[handle]
	if !ok || entry.Consumed {
		e.mu.Unlock()
		return nil, ErrEvidenceExpired
	}
	released := entry.PinnedCount
	newSubPins := 0
	if s, exists := e.subsByID[entry.WatchID]; exists {
		newSubPins = s.PinnedCount - released
		if newSubPins < 0 {
			newSubPins = 0
		}
	}
	watchID := entry.WatchID
	projectID := entry.ProjectID
	retainedHandle := entry.RetainedBodyHandle
	rows := slices.Clone(entry.Rows)
	e.mu.Unlock()

	if retainedHandle != "" {
		if e.retained == nil {
			return nil, ErrEvidenceExpired
		}
		loaded, loadErr := e.retained.LoadRetainedRows(ctx, retainedHandle)
		if loadErr != nil {
			return nil, ErrEvidenceExpired
		}
		rows = loaded
	}

	if e.store != nil {
		if err := e.store.ConsumeRetrievalAtomic(ctx, handle, watchID, newSubPins); err != nil {
			return nil, err
		}
	}
	if retainedHandle != "" && e.retained != nil {
		_ = e.retained.DeleteRetainedRows(ctx, retainedHandle)
	}

	e.mu.Lock()
	entry.Consumed = true
	entry.PinnedCount = 0
	if released > 0 {
		e.projectPins[projectID] -= released
		if e.projectPins[projectID] < 0 {
			e.projectPins[projectID] = 0
		}
		if s, exists := e.subsByID[watchID]; exists {
			s.PinnedCount = newSubPins
		}
	}
	e.mu.Unlock()

	if released > 0 {
		e.drainParkedDeliveries(ctx, projectID)
	}
	return rows, nil
}

// buildEnvelope prepares the DeliveryEnvelope and optional RetrievalEntry
// without mutating durable storage; the caller commits both atomically via
// DurableStore.CommitEvaluationAtomic.
func (e *Engine) buildEnvelope(
	sub *Subscription,
	snap EvalSnapshot,
	reason DeliveryReason,
	rows []Row,
	change *ChangeDescription,
	overflow *OverflowNotice,
	causalSet []string,
) (DeliveryEnvelope, *RetrievalEntry) {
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
	presID := fmt.Sprintf("pres_%s_%s", sub.WatchID, uuid.NewString())
	sub.PresentationReservedID = presID

	env := DeliveryEnvelope{
		Handle:                sub.Handle,
		WatchID:               sub.WatchID,
		StatementHash:         sub.StatementHash,
		Mode:                  sub.Analysis.Mode,
		Reason:                reason,
		PositionToken:         opaquePositionToken(snap.Position, sub.LastEvalID),
		Complete:              snap.Complete,
		TotalCount:            len(rows),
		DeliveredCount:        len(inlineRows),
		OmittedCount:          len(omittedRows),
		Change:                change,
		Overflow:              overflow,
		Rows:                  inlineRows,
		Untrusted:             untrusted,
		VisibilityFingerprint: sub.Route.VisibilityFingerprint,
		RecipientSessionID:    sub.Route.SessionID,
		RecipientOwnerID:      sub.Route.OwnerID,
		CapturedBootID:        e.bootID,
		PresentationClass:     pres,
		PresentationID:        presID,
		CausalWatchIDs:        appendSelfCausal(causalSet, sub.WatchID),
		DeliveredAt:           e.clock.Now(),
	}

	var retEntry *RetrievalEntry
	if len(omittedRows) > 0 {
		e.handleSeq++
		rh := fmt.Sprintf("ret_%s_%s", sub.WatchID, uuid.NewString())
		env.RetrievalHandle = rh
		pinned := 0
		if sub.Analysis.Mode == sqlshape.ModeOccurrence {
			pinned = len(omittedRows)
		}
		retEntry = &RetrievalEntry{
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
	}
	return env, retEntry
}

// emitOrPark rechecks current authorization and visibility binding before
// publication, rehydrates persistable rows from RetainedBodyStore when needed,
// parks if pin quota is full, delivers through PresentationArbiter (or
// OnDelivery) under env.PresentationID, and persists presentation_committed_id
// atomically.
func (e *Engine) emitOrPark(ctx context.Context, sub *Subscription, env DeliveryEnvelope) error {
	// Recheck authority and visibility binding right before publication.
	if env.Reason != DeliveryTerminal {
		if e.evaluator == nil || e.catalog == nil {
			return ErrAuthorityUnavailable
		}
		currentRoute, routeOK := e.resolveCurrentRoute(ctx, sub)
		if !routeOK {
			return ErrAuthorityUnavailable
		}
		auth, err := e.evaluator.Authorize(ctx, currentRoute, sub.Request)
		if err != nil || !auth.Compiled || len(auth.Withheld) > 0 || len(auth.Removed) > 0 {
			return ErrAuthorityUnavailable
		}
		if _, ref := sqlshape.Analyze(sub.Request, e.catalog, auth); ref != nil {
			return ErrAuthorityUnavailable
		}
		// Fail closed on missing/empty visibility fingerprint before disclosure.
		if env.Reason != DeliveryBasisChanged {
			if env.VisibilityFingerprint == "" || currentRoute.VisibilityFingerprint == "" {
				return ErrAuthorityUnavailable
			}
			if currentRoute.VisibilityFingerprint != env.VisibilityFingerprint {
				// Narrowing cleanup MUST be recoverable (never discard errors) and
				// MUST preserve unrelated pins on the subscription.
				if env.RetrievalHandle != "" {
					e.mu.Lock()
					released := 0
					if entry, ok := e.retrievals[env.RetrievalHandle]; ok {
						released = entry.PinnedCount
					}
					newSubPins := sub.PinnedCount - released
					if newSubPins < 0 {
						newSubPins = 0
					}
					e.mu.Unlock()
					if e.store != nil {
						if err := e.store.ConsumeRetrievalAtomic(ctx, env.RetrievalHandle, sub.WatchID, newSubPins); err != nil {
							return err
						}
					}
					e.mu.Lock()
					if entry, ok := e.retrievals[env.RetrievalHandle]; ok {
						entry.Consumed = true
						entry.PinnedCount = 0
					}
					sub.PinnedCount = newSubPins
					if released > 0 {
						e.projectPins[sub.Route.ProjectID] -= released
						if e.projectPins[sub.Route.ProjectID] < 0 {
							e.projectPins[sub.Route.ProjectID] = 0
						}
					}
					e.mu.Unlock()
					if released > 0 {
						e.drainParkedDeliveries(ctx, sub.Route.ProjectID)
					}
				}
				if env.RetainedBodyHandle != "" && e.retained != nil {
					if err := e.retained.DeleteRetainedRows(ctx, env.RetainedBodyHandle); err != nil {
						return err
					}
				}
				if sub.State != StateTerminal {
					if env.PresentationID != "" && e.store != nil {
						if err := e.store.CommitPresentation(ctx, sub.WatchID, env.PresentationID); err != nil {
							return err
						}
					}
					e.mu.Lock()
					rCopy := currentRoute
					sub.PendingEval = true
					sub.PendingVisReason = VisReadGrantChanged
					sub.PendingNewRoute = &rCopy
					e.mu.Unlock()
					return nil
				}
				// Completed one-shot narrowed before presentation: suppress stale rows
				// and deliver basis_changed without disclosing pre-narrowing rows.
				env.Reason = DeliveryBasisChanged
				env.VisibilityReason = VisReadGrantChanged
				env.Rows = nil
				env.DeliveredCount = 0
				env.OmittedCount = 0
				env.RetrievalHandle = ""
				env.RetainedBodyHandle = ""
				env.VisibilityFingerprint = currentRoute.VisibilityFingerprint
			}
		}
	}

	// Rehydrate persistable rows from RetainedBodyStore if stored out-of-line.
	if env.RetainedBodyHandle != "" && len(env.Rows) == 0 {
		if e.retained == nil {
			env.EvidenceExpired = true
			env.DeliveredCount = 0
		} else {
			loaded, err := e.retained.LoadRetainedRows(ctx, env.RetainedBodyHandle)
			if err != nil {
				env.EvidenceExpired = true
				env.DeliveredCount = 0
			} else {
				env.Rows = loaded
				env.DeliveredCount = len(loaded)
			}
		}
	}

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
				return nil
			}
			e.projectPins[proj] += entry.PinnedCount
			sub.PinnedCount += entry.PinnedCount
		}
	}
	e.mu.Unlock()

	if err := e.deliverEnvelope(ctx, env); err != nil {
		// Delivery was NOT confirmed; leave presentation_committed_id unset so
		// restart recovery retries presentation once under the same PresentationID.
		return err
	}
	if env.PresentationID != "" {
		if e.store != nil {
			if err := e.store.CommitPresentation(ctx, sub.WatchID, env.PresentationID); err != nil {
				return err
			}
		}
		if env.RetainedBodyHandle != "" && e.retained != nil {
			_ = e.retained.DeleteRetainedRows(ctx, env.RetainedBodyHandle)
		}
		e.mu.Lock()
		sub.PresentationCommittedID = env.PresentationID
		e.mu.Unlock()
	}
	return nil
}

func (e *Engine) deliverEnvelope(ctx context.Context, env DeliveryEnvelope) error {
	if e.arbiter != nil {
		return e.arbiter.Present(ctx, env.PresentationID, env)
	}
	if e.onDelivery != nil {
		return e.onDelivery(env)
	}
	return nil
}

// drainParkedDeliveries releases parked deliveries in FIFO order when pins are
// freed without raising a source advance or running any extra evaluation.
func (e *Engine) drainParkedDeliveries(ctx context.Context, projectID string) {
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
		if err := e.deliverEnvelope(ctx, it.env); err != nil {
			continue
		}
		if it.env.PresentationID != "" {
			if e.store != nil {
				if err := e.store.CommitPresentation(ctx, it.sub.WatchID, it.env.PresentationID); err != nil {
					continue
				}
			}
			e.mu.Lock()
			it.sub.PresentationCommittedID = it.env.PresentationID
			e.mu.Unlock()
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
