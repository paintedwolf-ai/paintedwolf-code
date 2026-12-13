package cacherefresh

import (
	"context"
	"encoding/json"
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

func captureAdmissionPricingBasis(ctx context.Context, tracker cost.CostTracker, prefix CandidatePrefix) (pricing.Rate, string, time.Time, bool) {
	if tracker == nil {
		return pricing.Rate{}, "", time.Time{}, false
	}
	demandTokens := prefix.TotalCheckpointTokens() + prefix.FramingUncachedTokens
	if demandTokens <= 0 {
		return pricing.Rate{}, "", time.Time{}, false
	}
	est, err := tracker.Estimate(ctx, prefix.Scope.ProviderID, prefix.Scope.Model, cost.TokenUsage{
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
