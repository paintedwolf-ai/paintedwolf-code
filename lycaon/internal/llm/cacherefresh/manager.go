package cacherefresh

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
)

type agentKey struct {
	sessionID string
	agentID   string
}

type handoffEntry struct {
	prefix    CandidatePrefix
	expiresAt time.Time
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
	}
}

func (m *Manager) now() time.Time {
	if m.clock != nil {
		return m.clock.Now()
	}
	return time.Now().UTC()
}

// RecordForegroundSuccess retains the last eligible foreground prefix in
// bounded transient memory during the request-to-tool handoff window.
func (m *Manager) RecordForegroundSuccess(prefix CandidatePrefix) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return false
	}
	key := agentKey{sessionID: prefix.SessionID, agentID: prefix.AgentID}
	// Starting a new foreground result supersedes any prior park or handoff.
	m.cancelParkLocked(key)
	delete(m.handoff, key)

	if prefix.SessionID == "" || prefix.AgentID == "" || prefix.HistoryTTL <= 0 || prefix.HistoryCheckpointTokens <= 0 {
		return false
	}
	if m.hooks.MaxRequestBytes > 0 && prefix.RequestByteSize > m.hooks.MaxRequestBytes {
		return false
	}
	// Require provider usage confirming an eligible cache read/write reaching
	// the history checkpoint.
	if !prefix.OriginUsage.Reported() || prefix.OriginUsage.Incomplete {
		return false
	}
	covered := prefix.OriginUsage.CacheReadInputTokens + prefix.OriginUsage.CacheCreationInputTokens
	if covered < prefix.HistoryCheckpointTokens {
		return false
	}
	if !prefix.Rates.Known {
		return false
	}
	m.handoff[key] = &handoffEntry{
		prefix:    prefix,
		expiresAt: m.now().Add(m.hooks.HandoffTTL),
	}
	return true
}

// DropHandoff drops any unparked transient prefix (for example when a tool
// completes without parking or the next foreground dispatch begins).
func (m *Manager) DropHandoff(sessionID, agentID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.handoff, agentKey{sessionID: sessionID, agentID: agentID})
}

// TransferToPark transfers ownership of a live handoff prefix to an eligible
// active park lease. Ineligible leases, expired handoffs, or missing prefixes
// drop the transient prefix and return false.
func (m *Manager) TransferToPark(lease Lease) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return false
	}
	key := agentKey{sessionID: lease.SessionID, agentID: lease.AgentID}
	entry, ok := m.handoff[key]
	delete(m.handoff, key)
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
	delete(m.handoff, key)
	m.cancelParkLocked(key)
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
	m.stopped = true
	clear(m.handoff)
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
		// Already due but still strictly before expiry: attempt once immediately.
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
	entry, ok := m.handoff[agentKey{sessionID: sessionID, agentID: agentID}]
	return ok && !m.now().After(entry.expiresAt)
}

// Step attempts one refresh for (sessionID, agentID) at the current clock time
// if due, eligible, within break-even & spend limits, and spare capacity is
// available.
func (m *Manager) Step(ctx context.Context, sessionID, agentID string) RefreshOutcome {
	m.mu.Lock()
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

	// Snapshot immutable state for lock-free checks and dispatch.
	lease := st.lease
	prefix := st.prefix
	cumSpend := st.cumulativeSpendNano
	gen := m.genSeq.Add(1)
	reqCtx, cancel := context.WithCancel(ctx)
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

	// 1. Re-verify lease & scope identity.
	if !lease.IsEligible() {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "lease_ineligible"}
	}
	if m.hooks.CurrentScope != nil {
		live := m.hooks.CurrentScope(sessionID, agentID)
		if live != prefix.Scope {
			cleanupFlight(true)
			return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "scope_changed"}
		}
	}
	if !prefix.Rates.Known {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "unknown_rates"}
	}

	// 2. Build non-generating refresh request without downgrading controls.
	req := prefix.Request
	req.MaxTokens = 0
	req.Debug.Purpose = modelcall.DispatchPurposeRefresh
	req.Debug.SessionID = sessionID
	if m.hooks.CheckEligibility != nil {
		if eligible, reason := m.hooks.CheckEligibility(req); !eligible {
			cleanupFlight(true)
			return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: reason}
		}
	}

	// 3. Break-even check (always applies even when spend-ceiling enforcement is disabled).
	hitCost := int64(prefix.HistoryCheckpointTokens)*prefix.Rates.CacheReadNanoPerToken +
		int64(prefix.FramingUncachedTokens)*prefix.Rates.BaseInputNanoPerToken
	fgSavings := int64(prefix.HistoryCheckpointTokens) * (prefix.Rates.CacheWriteNanoPerToken - prefix.Rates.CacheReadNanoPerToken)
	if fgSavings <= 0 || cumSpend+hitCost >= fgSavings {
		cleanupFlight(true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "break_even_exceeded"}
	}

	// 4. Outbound secret screening before admission.
	if m.hooks.Screen != nil {
		if err := m.hooks.Screen(reqCtx, req); err != nil {
			cleanupFlight(true)
			return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "screening_failed"}
		}
	}

	// 5. Full-miss headroom reservation (respects user spend-ceiling enforcement setting).
	missCost := int64(prefix.HistoryCheckpointTokens)*prefix.Rates.CacheWriteNanoPerToken +
		int64(prefix.FramingUncachedTokens)*prefix.Rates.BaseInputNanoPerToken
	var releaseHeadroom func()
	if m.hooks.SpendSettings != nil {
		settings, currentSpend := m.hooks.SpendSettings(sessionID)
		if settings.EnforceCeiling && settings.CeilingNanoUSD > 0 && currentSpend+missCost > settings.CeilingNanoUSD {
			cleanupFlight(true)
			return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "insufficient_spend_headroom"}
		}
	}
	if m.hooks.ReserveHeadroom != nil {
		rel, ok := m.hooks.ReserveHeadroom(sessionID, missCost)
		if !ok {
			cleanupFlight(true)
			return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "headroom_reservation_refused"}
		}
		releaseHeadroom = rel
		defer func() {
			if releaseHeadroom != nil {
				releaseHeadroom()
			}
		}()
	}

	// 6. Spare-capacity non-blocking try-admission.
	if m.hooks.TryAdmit != nil {
		releaseSlot, admitted := m.hooks.TryAdmit(reqCtx, prefix.Scope.ProviderID)
		if !admitted {
			cleanupFlight(false)
			return RefreshOutcome{Suppressed: true, Reason: "no_spare_capacity"}
		}
		defer releaseSlot()
	}

	// 7. Recheck lease ownership AFTER nonblocking admission (Decision 004).
	if !m.stillOwnsFlight(key, lease.LeaseID, gen) || reqCtx.Err() != nil {
		cleanupFlight(false)
		return RefreshOutcome{Suppressed: true, Reason: "superseded_before_send"}
	}

	// 8. Begin ledger entry before sending so accepted sends are accounted once.
	callID := fmt.Sprintf("refresh-%s-%d", lease.LeaseID, m.callSeq.Add(1))
	req.Debug.CallID = callID
	startedAt := m.now()
	if m.hooks.Ledger != nil {
		_ = m.hooks.Ledger.BeginCall(context.Background(), cost.UsageEvent{
			ID:         callID,
			SessionID:  sessionID,
			ProviderID: prefix.Scope.ProviderID,
			Model:      prefix.Scope.Model,
			Caller:     modelcall.DispatchPurposeRefresh,
			StartedAt:  startedAt,
		})
	}

	res := DispatchResult{Err: fmt.Errorf("refresh dispatch hook unset")}
	if m.hooks.Dispatch != nil {
		res = m.hooks.Dispatch(reqCtx, req)
	}

	// 9. Accounting runs on background context even if canceled mid-flight so
	// an accepted provider call is still accounted once.
	actualCostNano := computeActualCostNano(res.Usage, prefix.Rates)
	if !res.Accepted {
		if m.hooks.Ledger != nil {
			_ = m.hooks.Ledger.VoidCall(context.Background(), callID)
		}
		cleanupFlight(true)
		return RefreshOutcome{Attempted: true, EndedForPark: true, Reason: "dispatch_not_accepted", CallID: callID}
	}

	if res.Err != nil || !res.Usage.Reported() || res.Usage.Incomplete {
		if m.hooks.Ledger != nil {
			_ = m.hooks.Ledger.MarkCallUnknown(context.Background(), callID)
		}
		cleanupFlight(true)
		reason := "dispatch_error"
		if res.Err == nil {
			reason = "unknown_usage"
		}
		return RefreshOutcome{Attempted: true, EndedForPark: true, Reason: reason, CallID: callID, Usage: res.Usage}
	}

	if m.hooks.Tracker != nil {
		costCopy := actualCostNano
		_ = m.hooks.Tracker.RecordUsage(context.Background(), cost.UsageEvent{
			ID:                         callID,
			CallCount:                  1,
			SessionID:                  sessionID,
			ProviderID:                 prefix.Scope.ProviderID,
			Model:                      prefix.Scope.Model,
			PromptTokens:               res.Usage.PromptTokens,
			CompletionTokens:           res.Usage.CompletionTokens,
			CacheReadInputTokens:       res.Usage.CacheReadInputTokens,
			CacheCreationInputTokens:   res.Usage.CacheCreationInputTokens,
			CacheCreation1HInputTokens: res.Usage.CacheCreation1HInputTokens,
			EstimatedNanoUSD:           &costCopy,
			Caller:                     modelcall.DispatchPurposeRefresh,
			StartedAt:                  startedAt,
			UsageSource:                cost.UsageFromProvider,
		})
	}

	// Provider miss (cache read failed to cover history checkpoint) ends refresh for this park.
	if res.Usage.CacheReadInputTokens < prefix.HistoryCheckpointTokens {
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

func (m *Manager) stillOwnsFlight(key agentKey, leaseID string, gen uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return false
	}
	cur, ok := m.parks[key]
	return ok && !cur.disabled && cur.lease.LeaseID == leaseID && cur.inFlightGen == gen
}

func computeActualCostNano(u modelcall.TokenUsage, r RateSpec) int64 {
	if !r.Known || !u.Reported() {
		return 0
	}
	uncached := max(0, u.PromptTokens-u.CacheReadInputTokens-u.CacheCreationInputTokens)
	return int64(u.CacheReadInputTokens)*r.CacheReadNanoPerToken +
		int64(u.CacheCreationInputTokens)*r.CacheWriteNanoPerToken +
		int64(uncached)*r.BaseInputNanoPerToken
}
