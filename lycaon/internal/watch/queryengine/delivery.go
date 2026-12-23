package queryengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch"
)

// ErrAuthorityUnavailable is returned when durable restore or retrieval lacks
// an authoritative evaluator or catalog binding (fail closed).
var ErrAuthorityUnavailable = errors.New("authoritative evaluator or catalog binding unavailable")

// ErrAuthorityOutage distinguishes a transient storage/resolver outage from
// durable revocation so live subscriptions are neither disclosed nor destroyed.
var ErrAuthorityOutage = errors.New("authority resolver temporarily unavailable")

// ErrAuthorityRevoked signals durable loss of principal, grant, profile,
// workspace, or root authority for a subscription.
var ErrAuthorityRevoked = errors.New("subscription authority revoked")

// ErrScreeningUnavailable is returned when secret screening authority is
// missing; persistable rows must never be retained unscreened.
var ErrScreeningUnavailable = errors.New("secret screening authority unavailable")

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

	// Recheck live principal/grants/visibility authority before disclosing rows.
	liveRoute, lErr := e.resolveLiveRoute(ctx, sub)
	if lErr != nil {
		if errors.Is(lErr, ErrAuthorityOutage) {
			return nil, lErr
		}
		return nil, ErrEvidenceExpired
	}
	if liveRoute.SessionID != caller.SessionID || liveRoute.OwnerID != caller.OwnerID ||
		liveRoute.VisibilityFingerprint == "" || liveRoute.VisibilityFingerprint != caller.VisibilityFingerprint {
		return nil, ErrEvidenceExpired
	}
	auth, err := e.evaluator.Authorize(ctx, liveRoute, subReq)
	if err != nil {
		if errors.Is(err, ErrAuthorityOutage) {
			return nil, err
		}
		return nil, ErrEvidenceExpired
	}
	if !auth.Compiled || len(auth.Withheld) > 0 || len(auth.Removed) > 0 {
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

// authorizeAndPrepareDelivery rechecks live authority and visibility binding
// before publication, handles visibility narrowing cleanup recoverably, and
// rehydrates persistable rows from RetainedBodyStore.
// Returns (preparedEnv, shouldDeliver, err).
func (e *Engine) authorizeAndPrepareDelivery(ctx context.Context, sub *Subscription, env DeliveryEnvelope) (DeliveryEnvelope, bool, error) {
	if env.Reason != DeliveryTerminal {
		if e.evaluator == nil || e.catalog == nil {
			return env, false, ErrAuthorityUnavailable
		}
		currentRoute, routeErr := e.resolveLiveRoute(ctx, sub)
		if routeErr != nil {
			return env, false, routeErr
		}
		auth, err := e.evaluator.Authorize(ctx, currentRoute, sub.Request)
		if err != nil {
			if errors.Is(err, ErrAuthorityOutage) {
				return env, false, err
			}
			return env, false, ErrAuthorityRevoked
		}
		if !auth.Compiled || len(auth.Withheld) > 0 || len(auth.Removed) > 0 {
			return env, false, ErrAuthorityRevoked
		}
		if _, ref := sqlshape.Analyze(sub.Request, e.catalog, auth); ref != nil {
			return env, false, ErrAuthorityRevoked
		}
		// Fail closed on missing/empty visibility fingerprint before disclosure.
		if env.Reason != DeliveryBasisChanged {
			if env.VisibilityFingerprint == "" || currentRoute.VisibilityFingerprint == "" {
				return env, false, ErrAuthorityRevoked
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
							return env, false, err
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
						return env, false, err
					}
				}
				if sub.State != StateTerminal {
					if env.PresentationID != "" && e.store != nil {
						if err := e.store.CommitPresentation(ctx, sub.WatchID, env.PresentationID); err != nil {
							return env, false, err
						}
					}
					e.mu.Lock()
					rCopy := currentRoute
					sub.PendingEval = true
					sub.PendingVisReason = VisReadGrantChanged
					sub.PendingNewRoute = &rCopy
					e.mu.Unlock()
					e.scheduled()
					return env, false, nil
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
	return env, true, nil
}

// emitOrPark rechecks current authorization and visibility binding before
// publication, rehydrates persistable rows from RetainedBodyStore when needed,
// parks if pin quota is full, delivers through PresentationArbiter (or
// OnDelivery) under env.PresentationID, and persists presentation_committed_id
// atomically.
func (e *Engine) emitOrPark(ctx context.Context, sub *Subscription, env DeliveryEnvelope) error {
	prepEnv, deliver, err := e.authorizeAndPrepareDelivery(ctx, sub, env)
	if err != nil || !deliver {
		return err
	}
	env = prepEnv

	e.mu.Lock()
	if env.RetrievalHandle != "" {
		if entry, ok := e.retrievals[env.RetrievalHandle]; ok && entry.PinnedCount > 0 {
			proj := sub.Route.ProjectID
			if e.projectPins[proj]+entry.PinnedCount > e.pinQuota {
				e.parkLocked(sub, env)
				e.mu.Unlock()
				return nil
			}
			e.projectPins[proj] += entry.PinnedCount
			sub.PinnedCount += entry.PinnedCount
		}
	}
	e.mu.Unlock()

	if err := e.confirmDelivery(ctx, sub, env); err != nil {
		// Not confirmed: the pins go back, and the next attempt keeps the same
		// presentation ID.
		if env.RetrievalHandle != "" {
			e.mu.Lock()
			if entry, ok := e.retrievals[env.RetrievalHandle]; ok && entry.PinnedCount > 0 {
				e.projectPins[sub.Route.ProjectID] = max(0, e.projectPins[sub.Route.ProjectID]-entry.PinnedCount)
				sub.PinnedCount = max(0, sub.PinnedCount-entry.PinnedCount)
			}
			e.mu.Unlock()
		}
		return err
	}
	return nil
}

func (e *Engine) confirmDelivery(ctx context.Context, sub *Subscription, env DeliveryEnvelope) error {
	if err := e.deliverEnvelope(ctx, env); err != nil {
		return err
	}
	if env.PresentationID == "" {
		return nil
	}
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
	return nil
}

// deliverOrRetry keeps a delivery that failed and arranges the next attempt
// under the same presentation ID.
func (e *Engine) deliverOrRetry(ctx context.Context, sub *Subscription, env DeliveryEnvelope) {
	if err := e.emitOrPark(ctx, sub, env); err == nil {
		return
	}
	e.mu.Lock()
	e.parkLocked(sub, env)
	e.retryDeliveriesLocked(sub.Route.ProjectID)
	e.mu.Unlock()
	e.scheduled()
}

func (e *Engine) parkLocked(sub *Subscription, env DeliveryEnvelope) {
	project := sub.Route.ProjectID
	sub.DeliveryParked = true
	sub.ParkedEnvelopes = append(sub.ParkedEnvelopes, env)
	if !slices.Contains(e.parkedQueue[project], sub.WatchID) {
		e.parkedQueue[project] = append(e.parkedQueue[project], sub.WatchID)
	}
}

func (e *Engine) retryDeliveriesLocked(projectID string) {
	e.deadlines.Upsert(watch.KindSubscriptionDelivery, projectID, e.clock.Now().Add(retryDelays[len(retryDelays)-1]))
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
// Every drained entry is reauthorized live, retains pending ownership on
// transient delivery/ack/outage failures with zero pin leaks, and settles or
// explicitly retires terminal work.
func (e *Engine) drainParkedDeliveries(ctx context.Context, projectID string) {
	e.mu.Lock()
	queue := e.parkedQueue[projectID]
	delete(e.parkedQueue, projectID)
	e.mu.Unlock()

	var remainingQueue []string
	failed := false
	for _, watchID := range queue {
		e.mu.Lock()
		sub := e.subsByID[watchID]
		if sub == nil {
			e.mu.Unlock()
			continue
		}
		// Another delivery may park while this one runs, so take these out and
		// put back in front what still waits.
		envelopes := sub.ParkedEnvelopes
		sub.ParkedEnvelopes = nil
		subState := sub.State
		subTerminal := sub.Terminal
		e.mu.Unlock()

		if len(envelopes) == 0 {
			e.mu.Lock()
			sub.DeliveryParked = false
			e.mu.Unlock()
			continue
		}

		// Explicitly retire non-terminal parked envelopes for revoked/canceled
		// terminal subscriptions; completed one-shots and owed terminal notices
		// still settle through live authorization.
		if subState == StateTerminal && subTerminal != TerminalCompleted {
			var keepForRetry []DeliveryEnvelope
			for _, env := range envelopes {
				if env.Reason == DeliveryTerminal {
					if err := e.deliverEnvelope(ctx, env); err != nil {
						keepForRetry = append(keepForRetry, env)
						continue
					}
					if env.PresentationID != "" && e.store != nil {
						if err := e.store.CommitPresentation(ctx, sub.WatchID, env.PresentationID); err != nil {
							keepForRetry = append(keepForRetry, env)
							continue
						}
					}
					continue
				}
				// Retire stale non-terminal envelope: consume retrieval & delete retained body.
				if env.RetrievalHandle != "" && e.store != nil {
					_ = e.store.ConsumeRetrievalAtomic(ctx, env.RetrievalHandle, sub.WatchID, 0)
				}
				if env.RetainedBodyHandle != "" && e.retained != nil {
					_ = e.retained.DeleteRetainedRows(ctx, env.RetainedBodyHandle)
				}
				if env.PresentationID != "" && e.store != nil {
					_ = e.store.CommitPresentation(ctx, sub.WatchID, env.PresentationID)
				}
			}
			failed = failed || len(keepForRetry) > 0
			if e.repark(sub, keepForRetry) {
				remainingQueue = append(remainingQueue, watchID)
			}
			continue
		}

		var stillParked []DeliveryEnvelope
		for _, env := range envelopes {
			// Check pin quota before reauthorizing so we don't thrash when full.
			e.mu.Lock()
			needed := 0
			if env.RetrievalHandle != "" {
				if entry, ok := e.retrievals[env.RetrievalHandle]; ok && !entry.Consumed {
					needed = entry.PinnedCount
				}
			}
			fits := needed == 0 || e.projectPins[projectID]+needed <= e.pinQuota
			e.mu.Unlock()
			if !fits {
				stillParked = append(stillParked, env)
				continue
			}

			// Reauthorize live before disclosure!
			prepEnv, shouldDeliver, authErr := e.authorizeAndPrepareDelivery(ctx, sub, env)
			if authErr != nil {
				if errors.Is(authErr, ErrAuthorityOutage) {
					// Transient outage: retain pending ownership without disclosing or retiring.
					failed = true
					stillParked = append(stillParked, env)
					continue
				}
				// Durable revocation: explicitly retire the parked envelope without disclosure.
				if env.RetrievalHandle != "" && e.store != nil {
					e.mu.Lock()
					newPins := sub.PinnedCount - needed
					if newPins < 0 {
						newPins = 0
					}
					e.mu.Unlock()
					_ = e.store.ConsumeRetrievalAtomic(ctx, env.RetrievalHandle, sub.WatchID, newPins)
					e.mu.Lock()
					if entry, ok := e.retrievals[env.RetrievalHandle]; ok {
						entry.Consumed = true
						entry.PinnedCount = 0
					}
					e.mu.Unlock()
				}
				if env.RetainedBodyHandle != "" && e.retained != nil {
					_ = e.retained.DeleteRetainedRows(ctx, env.RetainedBodyHandle)
				}
				if env.PresentationID != "" && e.store != nil {
					_ = e.store.CommitPresentation(ctx, sub.WatchID, env.PresentationID)
				}
				continue
			}
			if !shouldDeliver {
				// Visibility narrowed on an active subscription; authorizeAndPrepareDelivery
				// already cleaned up retrieval/retained body and scheduled re-evaluation.
				continue
			}

			// Reserve pins atomically; re-check quota under lock.
			e.mu.Lock()
			reserved := 0
			if prepEnv.RetrievalHandle != "" {
				if entry, ok := e.retrievals[prepEnv.RetrievalHandle]; ok && !entry.Consumed {
					reserved = entry.PinnedCount
				}
			}
			if reserved > 0 && e.projectPins[projectID]+reserved > e.pinQuota {
				e.mu.Unlock()
				stillParked = append(stillParked, env)
				continue
			}
			if reserved > 0 {
				e.projectPins[projectID] += reserved
				sub.PinnedCount += reserved
			}
			e.mu.Unlock()

			rollbackPins := func() {
				if reserved > 0 {
					e.mu.Lock()
					e.projectPins[projectID] -= reserved
					if e.projectPins[projectID] < 0 {
						e.projectPins[projectID] = 0
					}
					sub.PinnedCount -= reserved
					if sub.PinnedCount < 0 {
						sub.PinnedCount = 0
					}
					e.mu.Unlock()
				}
			}

			if err := e.confirmDelivery(ctx, sub, prepEnv); err != nil {
				rollbackPins()
				failed = true
				stillParked = append(stillParked, env)
			}
		}

		if e.repark(sub, stillParked) {
			remainingQueue = append(remainingQueue, watchID)
		}
	}

	e.mu.Lock()
	for _, watchID := range e.parkedQueue[projectID] {
		if !slices.Contains(remainingQueue, watchID) {
			remainingQueue = append(remainingQueue, watchID)
		}
	}
	e.parkedQueue[projectID] = remainingQueue
	if failed {
		e.retryDeliveriesLocked(projectID)
	}
	e.mu.Unlock()
	if failed {
		e.scheduled()
	}
}

// repark puts deliveries back in front of any parked since and reports whether
// some wait.
func (e *Engine) repark(sub *Subscription, envelopes []DeliveryEnvelope) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	sub.ParkedEnvelopes = append(envelopes, sub.ParkedEnvelopes...)
	sub.DeliveryParked = len(sub.ParkedEnvelopes) > 0
	return sub.DeliveryParked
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
