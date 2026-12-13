package cacherefresh

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/pricing"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type agentKey struct {
	sessionID string
	agentID   string
}

type handoffEntry struct {
	prefix    CandidatePrefix
	expiresAt time.Time
	timer     *time.Timer
}

type parkState struct {
	lease                Lease
	prefix               CandidatePrefix
	lastRefreshStartedAt time.Time
	cumulativeSpendNano  int64
	disabled             bool
	inFlight             bool
	inFlightCancel       context.CancelFunc
	inFlightGen          uint64
}

// Manager coordinates transient prefix handoff and bounded proactive
// prompt-cache refreshes during eligible active host waits (Decision 004).
type Manager struct {
	mu      sync.Mutex
	clock   Clock
	hooks   Hooks
	handoff map[agentKey]*handoffEntry
	parks   map[agentKey]*parkState
	callSeq atomic.Uint64
	genSeq  atomic.Uint64
	stopped bool
	stopCh  chan struct{}
}

// NewManager constructs a refresh manager with empty transient state (a
// restarted host always waits for its next successful foreground request).
func NewManager(clock Clock, hooks Hooks) *Manager {
	if hooks.HandoffTTL <= 0 {
		hooks.HandoffTTL = DefaultHandoffTTL
	}
	if hooks.Horizon <= 0 {
		hooks.Horizon = DefaultRefreshHorizon
	}
	if hooks.LeadTime <= 0 {
		hooks.LeadTime = DefaultRefreshLeadTime
	}
	return &Manager{
		clock:   clock,
		hooks:   hooks,
		handoff: make(map[agentKey]*handoffEntry),
		parks:   make(map[agentKey]*parkState),
		stopCh:  make(chan struct{}),
	}
}

// Now returns the manager's clock time (or UTC wall clock when no clock was injected).
func (m *Manager) Now() time.Time {
	return m.now()
}

func (m *Manager) now() time.Time {
	if m.clock != nil {
		return m.clock.Now()
	}
	return time.Now().UTC()
}

// RecordForegroundSuccess retains an immutable deep copy of the last eligible
// foreground prefix truncated through its history checkpoint (never retaining
// volatile tail, captures, or mutable slices) during the handoff window.
func (m *Manager) RecordForegroundSuccess(prefix CandidatePrefix) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweepExpiredHandoffsLocked()
	if m.stopped {
		return false
	}
	key := agentKey{sessionID: prefix.SessionID, agentID: prefix.AgentID}
	m.cancelParkLocked(key)
	m.dropHandoffLocked(key)

	totalCheckpoint := prefix.TotalCheckpointTokens()
	if prefix.SessionID == "" || prefix.AgentID == "" || prefix.Scope.ProviderID == "" || prefix.Scope.Model == "" ||
		prefix.HistoryTTL <= 0 || prefix.HistoryDeltaTokens <= 0 || totalCheckpoint <= 0 {
		return false
	}
	// Require provider usage confirming an eligible cache read/write reaching
	// the cumulative history checkpoint.
	if !prefix.OriginUsage.Reported() || prefix.OriginUsage.Incomplete {
		return false
	}
	covered := prefix.OriginUsage.CacheReadInputTokens + prefix.OriginUsage.CacheCreationInputTokens
	if covered < totalCheckpoint {
		return false
	}
	if !prefix.Rates.Known || prefix.Rates.CacheWrite5MNanoPerToken <= 0 || prefix.Rates.CacheWrite1HNanoPerToken <= 0 {
		return false
	}

	clonedReq, actualBytes, ok := cloneImmutableCheckpointPrefix(prefix.Request)
	if !ok {
		return false
	}
	if prefix.RequestByteSize > actualBytes {
		actualBytes = prefix.RequestByteSize
	}
	if m.hooks.MaxRequestBytes > 0 && actualBytes > m.hooks.MaxRequestBytes {
		return false
	}
	prefix.Request = clonedReq
	prefix.RequestByteSize = actualBytes

	expiresAt := m.now().Add(m.hooks.HandoffTTL)
	entry := &handoffEntry{
		prefix:    prefix,
		expiresAt: expiresAt,
	}
	// Proactively release expired handoffs even if no subsequent Step/Transfer arrives.
	if m.clock == nil {
		entry.timer = time.AfterFunc(m.hooks.HandoffTTL, func() {
			m.mu.Lock()
			if cur, exists := m.handoff[key]; exists && cur == entry {
				delete(m.handoff, key)
			}
			m.mu.Unlock()
		})
	}
	m.handoff[key] = entry
	return true
}

// SweepExpiredHandoffs proactively releases any handoff entries past their TTL.
func (m *Manager) SweepExpiredHandoffs() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sweepExpiredHandoffsLocked()
}

func (m *Manager) sweepExpiredHandoffsLocked() int {
	now := m.now()
	removed := 0
	for key, entry := range m.handoff {
		if now.After(entry.expiresAt) {
			if entry.timer != nil {
				entry.timer.Stop()
			}
			delete(m.handoff, key)
			removed++
		}
	}
	return removed
}

func (m *Manager) dropHandoffLocked(key agentKey) {
	if entry, ok := m.handoff[key]; ok {
		if entry.timer != nil {
			entry.timer.Stop()
		}
		delete(m.handoff, key)
	}
}

// DropHandoff drops any unparked transient prefix (for example when a tool
// completes without parking or the next foreground dispatch begins).
func (m *Manager) DropHandoff(sessionID, agentID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dropHandoffLocked(agentKey{sessionID: sessionID, agentID: agentID})
}

// TransferToPark transfers ownership of a live handoff prefix to an eligible
// active park lease. Ineligible leases, expired handoffs, or missing prefixes
// drop the transient prefix and return false.
func (m *Manager) TransferToPark(lease Lease) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweepExpiredHandoffsLocked()
	if m.stopped {
		return false
	}
	key := agentKey{sessionID: lease.SessionID, agentID: lease.AgentID}
	entry, ok := m.handoff[key]
	m.dropHandoffLocked(key)
	if !ok || m.now().After(entry.expiresAt) || !lease.IsEligible() {
		return false
	}
	m.cancelParkLocked(key)
	m.parks[key] = &parkState{
		lease:                lease,
		prefix:               entry.prefix,
		lastRefreshStartedAt: entry.prefix.OriginStartedAt,
	}
	return true
}

// CancelForForeground immediately cancels and supersedes any in-flight refresh
// and drops all transient state for this agent without joining its response.
func (m *Manager) CancelForForeground(sessionID, agentID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := agentKey{sessionID: sessionID, agentID: agentID}
	m.dropHandoffLocked(key)
	m.cancelParkLocked(key)
}

// CancelSession immediately cancels and supersedes any in-flight refresh and
// drops all transient state for every agent in sessionID (used on user prompt
// interrupt, session stop/rewind/close, or non-wait turn completion).
func (m *Manager) CancelSession(sessionID string) {
	if sessionID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for key := range m.handoff {
		if key.sessionID == sessionID {
			m.dropHandoffLocked(key)
		}
	}
	for key := range m.parks {
		if key.sessionID == sessionID {
			m.cancelParkLocked(key)
		}
	}
}

// SettleLease ends refresh ownership for a specific leaseID. A stale or
// mismatched leaseID cannot disturb a newer lease.
func (m *Manager) SettleLease(sessionID, agentID, leaseID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := agentKey{sessionID: sessionID, agentID: agentID}
	if st, ok := m.parks[key]; ok && st.lease.LeaseID == leaseID {
		m.cancelParkLocked(key)
	}
}

// Stop cancels all active refreshes and releases all transient prefixes.
func (m *Manager) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.stopped {
		m.stopped = true
		close(m.stopCh)
	}
	for key := range m.handoff {
		m.dropHandoffLocked(key)
	}
	for key := range m.parks {
		m.cancelParkLocked(key)
	}
}

func (m *Manager) cancelParkLocked(key agentKey) {
	st, ok := m.parks[key]
	if !ok {
		return
	}
	if st.inFlightCancel != nil {
		st.inFlightCancel()
		st.inFlightCancel = nil
	}
	st.disabled = true
	delete(m.parks, key)
}

// NextDeadline returns the next due instant for an active park, or (zero, false)
// when no further refresh is schedulable (disabled, past expiry, or at/past the
// 1-hour horizon).
func (m *Manager) NextDeadline(sessionID, agentID string) (due time.Time, immediate bool, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return time.Time{}, false, false
	}
	st, exists := m.parks[agentKey{sessionID: sessionID, agentID: agentID}]
	if !exists || st.disabled {
		return time.Time{}, false, false
	}
	now := m.now()
	ttl := st.prefix.HistoryTTL
	expiry := st.lastRefreshStartedAt.Add(ttl)
	if !now.Before(expiry) {
		return time.Time{}, false, false
	}
	due = expiry.Add(-m.hooks.LeadTime)
	horizon := st.prefix.OriginStartedAt.Add(m.hooks.Horizon)
	if !due.Before(horizon) {
		return time.Time{}, false, false
	}
	if !now.Before(due) {
		if !now.Before(horizon) {
			return time.Time{}, false, false
		}
		return now, true, true
	}
	return due, false, true
}

// HasActivePark reports whether (sessionID, agentID) currently holds an active
// non-disabled park prefix in transient memory.
func (m *Manager) HasActivePark(sessionID, agentID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.parks[agentKey{sessionID: sessionID, agentID: agentID}]
	return ok && !st.disabled
}

// HasHandoff reports whether (sessionID, agentID) currently retains a handoff
// prefix in transient memory.
func (m *Manager) HasHandoff(sessionID, agentID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweepExpiredHandoffsLocked()
	_, ok := m.handoff[agentKey{sessionID: sessionID, agentID: agentID}]
	return ok
}

func (m *Manager) missingCriticalHook() string {
	switch {
	case m.hooks.CheckEligibility == nil:
		return "missing_hook:check_eligibility"
	case m.hooks.CurrentScope == nil:
		return "missing_hook:current_scope"
	case m.hooks.Screen == nil:
		return "missing_hook:screen"
	case m.hooks.TryAdmit == nil:
		return "missing_hook:try_admit"
	case m.hooks.SpendSettings == nil:
		return "missing_hook:spend_settings"
	case m.hooks.ReserveHeadroom == nil:
		return "missing_hook:reserve_headroom"
	case m.hooks.Ledger == nil:
		return "missing_hook:ledger"
	case m.hooks.Tracker == nil:
		return "missing_hook:tracker"
	case m.hooks.Dispatch == nil:
		return "missing_hook:dispatch"
	default:
		return ""
	}
}

// Step attempts one refresh for (sessionID, agentID) at the current clock time
// if due, eligible, within break-even & spend limits, and spare capacity is
// available. Fails closed if any critical prerequisite hook is absent.
func (m *Manager) Step(ctx context.Context, sessionID, agentID string) RefreshOutcome {
	if missing := m.missingCriticalHook(); missing != "" {
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: missing}
	}

	m.mu.Lock()
	m.sweepExpiredHandoffsLocked()
	if m.stopped {
		m.mu.Unlock()
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "manager_stopped"}
	}
	key := agentKey{sessionID: sessionID, agentID: agentID}
	st, ok := m.parks[key]
	if !ok || st.disabled {
		m.mu.Unlock()
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "no_active_park"}
	}
	if st.inFlight {
		m.mu.Unlock()
		return RefreshOutcome{Suppressed: true, Reason: "already_in_flight"}
	}

	now := m.now()
	ttl := st.prefix.HistoryTTL
	expiry := st.lastRefreshStartedAt.Add(ttl)
	horizon := st.prefix.OriginStartedAt.Add(m.hooks.Horizon)
	if !now.Before(expiry) {
		st.disabled = true
		delete(m.parks, key)
		m.mu.Unlock()
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "prefix_expired"}
	}
	if !now.Before(horizon) {
		st.disabled = true
		delete(m.parks, key)
		m.mu.Unlock()
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "horizon_reached"}
	}
	due := expiry.Add(-m.hooks.LeadTime)
	if now.Before(due) {
		m.mu.Unlock()
		return RefreshOutcome{Suppressed: true, Reason: "not_due_yet"}
	}

	lease := st.lease
	prefix := st.prefix
	cumSpend := st.cumulativeSpendNano
	gen := m.genSeq.Add(1)
	reqCtx, cancel := context.WithCancel(ctx)
	flight := &FlightBinding{Gen: gen, OriginScope: prefix.Scope}
	defer flight.Release()
	reqCtx = withFlight(reqCtx, flight)
	st.inFlight = true
	st.inFlightCancel = cancel
	st.inFlightGen = gen
	m.mu.Unlock()

	cleanupFlight := func(disable bool) {
		cancel()
		m.mu.Lock()
		defer m.mu.Unlock()
		if cur, exists := m.parks[key]; exists && cur.inFlightGen == gen && cur.lease.LeaseID == lease.LeaseID {
			cur.inFlight = false
			cur.inFlightCancel = nil
			if disable {
				cur.disabled = true
				delete(m.parks, key)
			}
		}
	}

	// 1. Re-verify lease, scope, and rates.
	if !lease.IsEligible() {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "lease_ineligible"}
	}
	if m.verifyLiveScope(sessionID, agentID, prefix.Scope) != prefix.Scope {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "scope_changed"}
	}
	if !prefix.Rates.Known {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "unknown_rates"}
	}

	// 2. Build non-generating refresh request without downgrading controls.
	req, _, ok := cloneImmutableCheckpointPrefix(prefix.Request)
	if !ok {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "invalid_checkpoint_prefix"}
	}
	req.MaxTokens = 0
	req.Debug.Purpose = modelcall.DispatchPurposeRefresh
	req.Debug.SessionID = sessionID
	// Preserve only the originating agent identity (never raw prompt sources) so
	// downstream scope, eligibility, screening, and dispatch hooks resolve the
	// exact originating agent even when multiple agents share one AgentType.
	req.Provenance = &modelcall.PromptProvenance{AgentID: agentID}
	if eligible, reason := m.hooks.CheckEligibility(req); !eligible {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: reason}
	}
	if m.hooks.ValidateWirePayload != nil {
		wireBytes, err := m.hooks.ValidateWirePayload(req)
		if err != nil {
			cleanupFlight(true)
			return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "wire_payload_invalid"}
		}
		if m.hooks.MaxRequestBytes > 0 && wireBytes > m.hooks.MaxRequestBytes {
			cleanupFlight(true)
			return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "wire_payload_exceeds_limit"}
		}
	}

	// 2b. Resolve the single authoritative admission pricing basis FIRST using
	// inclusive checkpoint + framing token demand (for accurate tier selection)
	// and fail closed on unavailable/unpriced live pricing.
	admittedRate, admittedSource, admittedAsOf, pricingOK := captureAdmissionPricingBasis(m.hooks.Tracker, prefix)
	if !pricingOK {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "pricing_unavailable"}
	}

	// 3. Whole-call break-even check using cost.ApplyRate against the admitted
	// pricing basis (no per-token rounding). Next foreground savings strictly
	// exclude already-warm standing tokens.
	hitCost, fgSavings, missCost, econOK := computeAdmittedEconomics(admittedRate, prefix)
	if !econOK {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "pricing_unavailable"}
	}
	if fgSavings <= 0 || cumSpend+hitCost >= fgSavings {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "break_even_exceeded"}
	}

	// 4. Outbound secret screening before admission.
	if err := m.hooks.Screen(reqCtx, req); err != nil {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "screening_failed"}
	}

	// 5. Full-miss headroom reservation using whole-call missCost from admittedRate.
	settings, currentSpend := m.hooks.SpendSettings(sessionID)
	if settings.EnforceCeiling && (settings.CeilingNanoUSD <= 0 || currentSpend+missCost > settings.CeilingNanoUSD) {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "insufficient_spend_headroom"}
	}
	reservedHeadroom := false
	if settings.EnforceCeiling {
		rel, reserved := m.hooks.ReserveHeadroom(sessionID, missCost)
		if !reserved {
			cleanupFlight(true)
			return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "headroom_reservation_refused"}
		}
		reservedHeadroom = true
		if rel != nil {
			defer rel()
		}
	}

	// 6. Spare-capacity non-blocking try-admission bound to (providerID, model).
	releaseSlot, admitted := m.hooks.TryAdmit(reqCtx, prefix.Scope.ProviderID, prefix.Scope.Model)
	if !admitted {
		cleanupFlight(false)
		return RefreshOutcome{Suppressed: true, Reason: "no_spare_capacity"}
	}
	if releaseSlot != nil {
		defer releaseSlot()
	}

	// 7. Full post-admission re-verification immediately before send (Decision 004):
	// lease ownership, live scope (credential/route/policy/controls/lineage),
	// eligibility, cancellation, TTL expiry, and 1h horizon.
	if !m.stillOwnsFlight(key, lease.LeaseID, gen) || reqCtx.Err() != nil {
		cleanupFlight(false)
		return RefreshOutcome{Suppressed: true, Reason: "superseded_before_send"}
	}
	postAdmitNow := m.now()
	if !postAdmitNow.Before(expiry) {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "prefix_expired_after_admission"}
	}
	if !postAdmitNow.Before(horizon) {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "horizon_reached_after_admission"}
	}
	if m.verifyLiveScope(sessionID, agentID, prefix.Scope) != prefix.Scope {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "scope_changed_after_admission"}
	}
	if eligible, reason := m.hooks.CheckEligibility(req); !eligible {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: reason}
	}
	if m.hooks.ValidateWirePayload != nil {
		wireBytes, err := m.hooks.ValidateWirePayload(req)
		if err != nil {
			cleanupFlight(true)
			return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "wire_payload_invalid"}
		}
		if m.hooks.MaxRequestBytes > 0 && wireBytes > m.hooks.MaxRequestBytes {
			cleanupFlight(true)
			return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "wire_payload_exceeds_limit"}
		}
	}
	// Re-check spend settings after admission so a ceiling lowered or enabled
	// while waiting stops the send before BeginCall/Dispatch.
	postSettings, postSpend := m.hooks.SpendSettings(sessionID)
	if postSettings.EnforceCeiling {
		if postSettings.CeilingNanoUSD <= 0 || postSpend+missCost > postSettings.CeilingNanoUSD {
			cleanupFlight(true)
			return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "insufficient_spend_headroom_after_admission"}
		}
		if !reservedHeadroom {
			rel, reserved := m.hooks.ReserveHeadroom(sessionID, missCost)
			if !reserved {
				cleanupFlight(true)
				return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "headroom_reservation_refused_after_admission"}
			}
			reservedHeadroom = true
			if rel != nil {
				defer rel()
			}
		}
	}

	// 7b. Re-verify the admission pricing basis after admission (before BeginCall)
	// so any pre-dispatch tariff drift or unavailability aborts with 0 sends.
	postRate, _, _, postPricingOK := captureAdmissionPricingBasis(m.hooks.Tracker, prefix)
	if !postPricingOK {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "pricing_unavailable"}
	}
	if !pricingRatesEqual(admittedRate, postRate) {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "pricing_changed_after_admission"}
	}

	// 8. Begin ledger entry before sending; fail closed if accounting cannot start.
	callID := fmt.Sprintf("refresh-%s-%d", lease.LeaseID, m.callSeq.Add(1))
	req.Debug.CallID = callID
	startedAt := postAdmitNow
	if err := m.hooks.Ledger.BeginCall(context.Background(), cost.UsageEvent{
		ID:              callID,
		SessionID:       sessionID,
		ParentSessionID: prefix.Scope.ParentSessionID,
		ProjectID:       prefix.Scope.ProjectID,
		ProviderID:      prefix.Scope.ProviderID,
		Model:           prefix.Scope.Model,
		Caller:          cost.CallerCacheRefresh,
		StartedAt:       startedAt,
	}); err != nil {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "ledger_begin_failed"}
	}

	res := m.hooks.Dispatch(reqCtx, req)

	// 9. Settlement ALWAYS runs on context.Background() so an accepted call
	// never loses cost accounting on foreground cancellation. Price actual
	// reported usage strictly against the admission pricing basis captured
	// before dispatch (never re-querying live tariffs after dispatch).
	if !res.Accepted {
		_ = m.hooks.Ledger.VoidCall(context.Background(), callID)
		cleanupFlight(true)
		return RefreshOutcome{Attempted: true, EndedForPark: true, Reason: "dispatch_not_accepted", CallID: callID}
	}

	if res.Err != nil || !res.Usage.Reported() || res.Usage.Incomplete {
		_ = m.hooks.Ledger.MarkCallUnknown(context.Background(), callID)
		cleanupFlight(true)
		reason := "dispatch_error"
		if res.Err == nil {
			reason = "unknown_usage"
		}
		return RefreshOutcome{Attempted: true, EndedForPark: true, Reason: reason, CallID: callID, Usage: res.Usage}
	}

	actualTokenUsage := cost.TokenUsage{
		PromptTokens:               res.Usage.PromptTokens,
		CompletionTokens:           res.Usage.CompletionTokens,
		CacheReadInputTokens:       res.Usage.CacheReadInputTokens,
		CacheCreationInputTokens:   res.Usage.CacheCreationInputTokens,
		CacheCreation1HInputTokens: res.Usage.CacheCreation1HInputTokens,
	}
	settledEst := cost.ApplyRate(admittedRate, actualTokenUsage)
	estNano, cacheSavingsNano, convErr := settledEst.NanoUSD()
	var actualCostNano int64
	if estNano != nil {
		actualCostNano = *estNano
	}
	pricingUncertain := convErr != nil || settledEst.Unpriced || settledEst.UnpricedTokens > 0 || settledEst.RateSnapshot == nil

	usageEvt := cost.UsageEvent{
		ID:                         callID,
		CallCount:                  1,
		SessionID:                  sessionID,
		ParentSessionID:            prefix.Scope.ParentSessionID,
		ProjectID:                  prefix.Scope.ProjectID,
		ProviderID:                 prefix.Scope.ProviderID,
		Model:                      prefix.Scope.Model,
		PromptTokens:               res.Usage.PromptTokens,
		CompletionTokens:           res.Usage.CompletionTokens,
		CacheReadInputTokens:       res.Usage.CacheReadInputTokens,
		CacheCreationInputTokens:   res.Usage.CacheCreationInputTokens,
		CacheCreation1HInputTokens: res.Usage.CacheCreation1HInputTokens,
		EstimatedNanoUSD:           estNano,
		CacheSavingsNanoUSD:        cacheSavingsNano,
		Caller:                     cost.CallerCacheRefresh,
		StartedAt:                  startedAt,
		UsageSource:                cost.UsageFromProvider,
		RateSnapshot:               settledEst.RateSnapshot,
		PricingSource:              admittedSource,
		PricedAsOf:                 admittedAsOf,
		UnpricedTokens:             settledEst.UnpricedTokens,
		UnpricedCacheTokens:        settledEst.UnpricedCacheTokens,
		Unpriced:                   settledEst.Unpriced || convErr != nil,
	}
	if err := m.hooks.Tracker.RecordUsage(context.Background(), usageEvt); err != nil {
		// Honor accounting failure: preserve uncertain settlement via MarkCallUnknown
		// and end refreshes for this park without retrying an accepted send.
		_ = m.hooks.Ledger.MarkCallUnknown(context.Background(), callID)
		cleanupFlight(true)
		return RefreshOutcome{
			Attempted:    true,
			Succeeded:    false,
			EndedForPark: true,
			Reason:       "accounting_failed",
			CallID:       callID,
			Usage:        res.Usage,
			CostNanoUSD:  actualCostNano,
		}
	}
	if pricingUncertain {
		cleanupFlight(true)
		return RefreshOutcome{
			Attempted:    true,
			Succeeded:    false,
			EndedForPark: true,
			Reason:       "pricing_uncertain",
			CallID:       callID,
			Usage:        res.Usage,
			CostNanoUSD:  actualCostNano,
		}
	}

	// Provider miss (cache read failed to cover cumulative history checkpoint) ends refresh for this park.
	if res.Usage.CacheReadInputTokens < prefix.TotalCheckpointTokens() {
		cleanupFlight(true)
		return RefreshOutcome{
			Attempted:    true,
			Succeeded:    false,
			EndedForPark: true,
			Reason:       "provider_cache_miss",
			CallID:       callID,
			Usage:        res.Usage,
			CostNanoUSD:  actualCostNano,
		}
	}

	// 10. Commit refresh start time and cumulative spend ONLY if this exact lease
	// & flight generation is still active (a canceled response cannot settle another lease).
	m.mu.Lock()
	if cur, exists := m.parks[key]; exists && cur.inFlightGen == gen && cur.lease.LeaseID == lease.LeaseID && !cur.disabled {
		cur.lastRefreshStartedAt = startedAt
		cur.cumulativeSpendNano += actualCostNano
		cur.inFlight = false
		cur.inFlightCancel = nil
	}
	m.mu.Unlock()
	cancel()

	return RefreshOutcome{
		Attempted:   true,
		Succeeded:   true,
		CallID:      callID,
		Usage:       res.Usage,
		CostNanoUSD: actualCostNano,
	}
}

func (m *Manager) verifyLiveScope(sessionID, agentID string, pinned ScopeFingerprint) ScopeFingerprint {
	if m.hooks.VerifyScope != nil {
		return m.hooks.VerifyScope(sessionID, agentID, pinned)
	}
	return m.hooks.CurrentScope(sessionID, agentID)
}

func (m *Manager) stillOwnsFlight(key agentKey, leaseID string, gen uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return false
	}
	cur, ok := m.parks[key]
	return ok && !cur.disabled && cur.lease.LeaseID == leaseID && cur.inFlightGen == gen
}

func cloneFloatPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func clonePricingRate(r pricing.Rate) pricing.Rate {
	out := pricing.Rate{
		InputPer1K:        cloneFloatPtr(r.InputPer1K),
		OutputPer1K:       cloneFloatPtr(r.OutputPer1K),
		CacheReadPer1K:    cloneFloatPtr(r.CacheReadPer1K),
		CacheWritePer1K:   cloneFloatPtr(r.CacheWritePer1K),
		CacheWrite1HPer1K: cloneFloatPtr(r.CacheWrite1HPer1K),
		Currency:          r.Currency,
	}
	if len(r.Tiers) > 0 {
		out.Tiers = make([]pricing.PromptTier, len(r.Tiers))
		for i, tier := range r.Tiers {
			out.Tiers[i] = pricing.PromptTier{
				AboveTokens: tier.AboveTokens,
				Rate:        clonePricingRate(tier.Rate),
			}
		}
	}
	return out
}

func floatPtrEqual(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func pricingRatesEqual(a, b pricing.Rate) bool {
	if a.Currency != b.Currency || len(a.Tiers) != len(b.Tiers) ||
		!floatPtrEqual(a.InputPer1K, b.InputPer1K) ||
		!floatPtrEqual(a.OutputPer1K, b.OutputPer1K) ||
		!floatPtrEqual(a.CacheReadPer1K, b.CacheReadPer1K) ||
		!floatPtrEqual(a.CacheWritePer1K, b.CacheWritePer1K) ||
		!floatPtrEqual(a.CacheWrite1HPer1K, b.CacheWrite1HPer1K) {
		return false
	}
	for i := range a.Tiers {
		ta, tb := a.Tiers[i], b.Tiers[i]
		if ta.AboveTokens != tb.AboveTokens || !pricingRatesEqual(ta.Rate, tb.Rate) {
			return false
		}
	}
	return true
}

func computeAdmittedEconomics(rate pricing.Rate, prefix CandidatePrefix) (hitNano, fgSavingsNano, missNano int64, ok bool) {
	totalCheckpoint := prefix.TotalCheckpointTokens()
	demandTokens := totalCheckpoint + prefix.FramingUncachedTokens
	if totalCheckpoint <= 0 || demandTokens <= 0 {
		return 0, 0, 0, false
	}
	hitEst := cost.ApplyRate(rate, cost.TokenUsage{
		PromptTokens:         demandTokens,
		CacheReadInputTokens: totalCheckpoint,
	})
	hitPtr, _, hitErr := hitEst.NanoUSD()
	if hitErr != nil || hitEst.Unpriced || hitEst.UnpricedTokens > 0 || hitPtr == nil {
		return 0, 0, 0, false
	}
	missEst := cost.ApplyRate(rate, cost.TokenUsage{
		PromptTokens:               demandTokens,
		CacheCreationInputTokens:   totalCheckpoint,
		CacheCreation1HInputTokens: prefix.StandingCheckpointTokens,
	})
	missPtr, _, missErr := missEst.NanoUSD()
	if missErr != nil || missEst.Unpriced || missEst.UnpricedTokens > 0 || missPtr == nil {
		return 0, 0, 0, false
	}
	// Evaluate next-foreground savings on HistoryDeltaTokens at the same
	// selected prompt tier (admittedRate is already tier-resolved for demandTokens).
	fgRewriteEst := cost.ApplyRate(rate, cost.TokenUsage{
		PromptTokens:             prefix.HistoryDeltaTokens,
		CacheCreationInputTokens: prefix.HistoryDeltaTokens,
	})
	fgReadEst := cost.ApplyRate(rate, cost.TokenUsage{
		PromptTokens:         prefix.HistoryDeltaTokens,
		CacheReadInputTokens: prefix.HistoryDeltaTokens,
	})
	rwPtr, _, rwErr := fgRewriteEst.NanoUSD()
	rdPtr, _, rdErr := fgReadEst.NanoUSD()
	if rwErr != nil || rdErr != nil || fgRewriteEst.Unpriced || fgReadEst.Unpriced || rwPtr == nil || rdPtr == nil {
		return 0, 0, 0, false
	}
	return *hitPtr, *rwPtr - *rdPtr, *missPtr, true
}

func captureAdmissionPricingBasis(tracker cost.CostTracker, prefix CandidatePrefix) (pricing.Rate, string, time.Time, bool) {
	if tracker == nil {
		return pricing.Rate{}, "", time.Time{}, false
	}
	demandTokens := prefix.TotalCheckpointTokens() + prefix.FramingUncachedTokens
	if demandTokens <= 0 {
		return pricing.Rate{}, "", time.Time{}, false
	}
	est, err := tracker.Estimate(context.Background(), prefix.Scope.ProviderID, prefix.Scope.Model, cost.TokenUsage{
		PromptTokens: demandTokens,
	})
	if err != nil || est.Unpriced || est.RateSnapshot == nil || !est.RateSnapshot.Valid() {
		return pricing.Rate{}, "", time.Time{}, false
	}
	return clonePricingRate(*est.RateSnapshot), est.PricingSource, est.PricedAsOf, true
}

// cloneImmutableCheckpointPrefix deep-copies req through its last history
// checkpoint, stripping any trailing volatile tail, captures, and mutable hooks.
func cloneImmutableCheckpointPrefix(req modelcall.CompletionRequest) (modelcall.CompletionRequest, int, bool) {
	lastHistoryIdx := -1
	for i, msg := range req.Messages {
		if msg.PromptCacheBreakpoint == api.PromptCacheTierHistory {
			lastHistoryIdx = i
		}
	}
	if lastHistoryIdx < 0 {
		return modelcall.CompletionRequest{}, 0, false
	}
	out := req
	out.ControlCapture = nil
	out.AttemptBudget = nil
	out.EmptyResponseRecovery = nil
	out.Provenance = nil
	// Explicit deep copy of messages and tools preserving non-JSON fields
	// (such as ModelReasoning) and exact 64-bit integer precision in ToolCall.Args
	// and ToolMeta.ArgsSchema without aliasing caller-owned mutable memory.
	out.Messages = make([]api.Message, lastHistoryIdx+1)
	for i := 0; i <= lastHistoryIdx; i++ {
		out.Messages[i] = deepCloneMessage(req.Messages[i])
	}
	if len(req.Tools) > 0 {
		out.Tools = make([]tools.ToolMeta, len(req.Tools))
		for i, tm := range req.Tools {
			out.Tools[i] = deepCloneToolMeta(tm)
		}
	}
	if req.ThinkingOverride != nil {
		ov := *req.ThinkingOverride
		if ov.Enabled != nil {
			b := *ov.Enabled
			ov.Enabled = &b
		}
		if ov.BudgetTokens != nil {
			bt := *ov.BudgetTokens
			ov.BudgetTokens = &bt
		}
		out.ThinkingOverride = &ov
	}
	raw, err := json.Marshal(struct {
		Messages []api.Message    `json:"messages"`
		Tools    []tools.ToolMeta `json:"tools,omitempty"`
	}{Messages: out.Messages, Tools: out.Tools})
	if err != nil {
		return modelcall.CompletionRequest{}, 0, false
	}
	return out, len(raw), true
}

func deepCloneMessage(m api.Message) api.Message {
	if len(m.ArtifactIDs) > 0 {
		m.ArtifactIDs = append([]string(nil), m.ArtifactIDs...)
	}
	if len(m.ToolCalls) > 0 {
		calls := make([]api.ToolCall, len(m.ToolCalls))
		for i, tc := range m.ToolCalls {
			tc.Args = deepCloneMap(tc.Args)
			tc.ExtraContent = deepCloneMap(tc.ExtraContent)
			calls[i] = tc
		}
		m.ToolCalls = calls
	}
	if m.ToolResult != nil {
		tr := *m.ToolResult
		if tr.Visual != nil {
			vis := *tr.Visual
			if len(vis.Bytes) > 0 {
				vis.Bytes = append([]byte(nil), vis.Bytes...)
			}
			if vis.RecordedAt != nil {
				tCopy := *vis.RecordedAt
				vis.RecordedAt = &tCopy
			}
			tr.Visual = &vis
		}
		m.ToolResult = &tr
	}
	if m.ModelReasoning != nil {
		mr := *m.ModelReasoning
		if len(mr.Details) > 0 {
			details := make([]json.RawMessage, len(mr.Details))
			for i, d := range mr.Details {
				details[i] = append(json.RawMessage(nil), d...)
			}
			mr.Details = details
		}
		m.ModelReasoning = &mr
	}
	return m
}

func deepCloneToolMeta(tm tools.ToolMeta) tools.ToolMeta {
	tm.ArgsSchema = deepCloneMap(tm.ArgsSchema)
	return tm
}

func deepCloneMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = deepCloneAny(v)
	}
	return out
}

func deepCloneAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return deepCloneMap(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = deepCloneAny(item)
		}
		return out
	case []string:
		return append([]string(nil), x...)
	case []byte:
		return append([]byte(nil), x...)
	case json.RawMessage:
		return append(json.RawMessage(nil), x...)
	default:
		// Primitives (int64, uint64, json.Number, float64, string, bool, nil) are immutable.
		return v
	}
}

// InvalidateAll cancels all active parks and clears pending handoffs (used when
// host policy, provider credentials, or routing planes reset).
func (m *Manager) InvalidateAll(_ string) {
	m.mu.Lock()
	var cancels []context.CancelFunc
	for key, st := range m.parks {
		st.disabled = true
		if st.inFlightCancel != nil {
			cancels = append(cancels, st.inFlightCancel)
			st.inFlightCancel = nil
		}
		delete(m.parks, key)
	}
	for key := range m.handoff {
		m.dropHandoffLocked(key)
	}
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}
