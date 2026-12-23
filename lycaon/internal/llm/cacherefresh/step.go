package cacherefresh

import (
	"context"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/pricing"
)

type stepFlight struct {
	key      agentKey
	lease    Lease
	prefix   CandidatePrefix
	cumSpend int64
	expiry   time.Time
	horizon  time.Time
	gen      uint64
	cancel   context.CancelFunc
	flight   *FlightBinding
}

type preparedRefresh struct {
	req            modelcall.CompletionRequest
	admittedRate   pricing.Rate
	admittedSource string
	admittedAsOf   time.Time
	missCost       int64
}

// Step attempts one refresh for (sessionID, agentID) at the current clock time
// if due, eligible, within break-even & spend limits, and spare capacity is
// available. Fails closed if any critical prerequisite hook is absent.
func (m *Manager) Step(ctx context.Context, sessionID, agentID string) RefreshOutcome {
	if missing := m.missingCriticalHook(); missing != "" {
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: missing}
	}

	reqCtx, cancel := context.WithCancel(ctx)
	f, early := m.beginStepFlight(sessionID, agentID, cancel)
	if early != nil {
		cancel()
		return *early
	}
	defer f.flight.Release()
	reqCtx = withFlight(reqCtx, f.flight)

	prep, early := m.prepareRefreshRequest(reqCtx, f)
	if early != nil {
		m.cleanupFlight(f, true)
		return *early
	}

	// Reserve full-miss headroom using whole-call missCost from admittedRate.
	settings, currentSpend := m.hooks.SpendSettings(sessionID)
	if settings.EnforceCeiling && (settings.CeilingNanoUSD <= 0 || currentSpend+prep.missCost > settings.CeilingNanoUSD) {
		m.cleanupFlight(f, true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "insufficient_spend_headroom"}
	}
	reservedHeadroom := false
	if settings.EnforceCeiling {
		rel, reserved := m.hooks.ReserveHeadroom(sessionID, prep.missCost)
		if !reserved {
			m.cleanupFlight(f, true)
			return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "headroom_reservation_refused"}
		}
		reservedHeadroom = true
		if rel != nil {
			defer rel()
		}
	}

	// Spare-capacity non-blocking try-admission bound to (providerID, model).
	releaseSlot, admitted := m.hooks.TryAdmit(reqCtx, f.prefix.Scope.ProviderID, f.prefix.Scope.Model)
	if !admitted {
		m.cleanupFlight(f, false)
		return RefreshOutcome{Suppressed: true, Reason: "no_spare_capacity"}
	}
	if releaseSlot != nil {
		defer releaseSlot()
	}

	postAdmitNow, postRel, disable, early := m.reverifyPostAdmission(reqCtx, f, prep, reservedHeadroom)
	if postRel != nil {
		defer postRel()
	}
	if early != nil {
		m.cleanupFlight(f, disable)
		return *early
	}

	return m.dispatchAndSettle(reqCtx, f, prep, postAdmitNow)
}

func (m *Manager) beginStepFlight(sessionID, agentID string, cancel context.CancelFunc) (stepFlight, *RefreshOutcome) {
	m.mu.Lock()
	m.sweepExpiredHandoffsLocked()
	if m.stopped {
		m.mu.Unlock()
		return stepFlight{}, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "manager_stopped"}
	}
	key := agentKey{sessionID: sessionID, agentID: agentID}
	st, ok := m.parks[key]
	if !ok || st.disabled {
		m.mu.Unlock()
		return stepFlight{}, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "no_active_park"}
	}
	if st.inFlight {
		m.mu.Unlock()
		return stepFlight{}, &RefreshOutcome{Suppressed: true, Reason: "already_in_flight"}
	}

	now := m.now()
	expiry := st.lastRefreshStartedAt.Add(st.prefix.HistoryTTL)
	horizon := st.prefix.OriginStartedAt.Add(m.hooks.Horizon)
	if !now.Before(expiry) {
		st.disabled = true
		delete(m.parks, key)
		m.mu.Unlock()
		return stepFlight{}, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "prefix_expired"}
	}
	if !now.Before(horizon) {
		st.disabled = true
		delete(m.parks, key)
		m.mu.Unlock()
		return stepFlight{}, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "horizon_reached"}
	}
	if now.Before(expiry.Add(-m.hooks.LeadTime)) {
		m.mu.Unlock()
		return stepFlight{}, &RefreshOutcome{Suppressed: true, Reason: "not_due_yet"}
	}

	gen := m.genSeq.Add(1)
	flight := &FlightBinding{Gen: gen, OriginScope: st.prefix.Scope}
	st.inFlight = true
	st.inFlightCancel = cancel
	st.inFlightGen = gen
	f := stepFlight{
		key:      key,
		lease:    st.lease,
		prefix:   st.prefix,
		cumSpend: st.cumulativeSpendNano,
		expiry:   expiry,
		horizon:  horizon,
		gen:      gen,
		cancel:   cancel,
		flight:   flight,
	}
	m.mu.Unlock()
	return f, nil
}

func (m *Manager) cleanupFlight(f stepFlight, disable bool) {
	f.cancel()
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, exists := m.parks[f.key]; exists && cur.inFlightGen == f.gen && cur.lease.LeaseID == f.lease.LeaseID {
		cur.inFlight = false
		cur.inFlightCancel = nil
		if disable {
			cur.disabled = true
			delete(m.parks, f.key)
		}
	}
}

func (m *Manager) prepareRefreshRequest(ctx context.Context, f stepFlight) (preparedRefresh, *RefreshOutcome) {
	if !f.lease.IsEligible() {
		return preparedRefresh{}, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "lease_ineligible"}
	}
	if m.verifyLiveScope(f.key.sessionID, f.key.agentID, f.prefix.Scope) != f.prefix.Scope {
		return preparedRefresh{}, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "scope_changed"}
	}
	if !f.prefix.Rates.Known {
		return preparedRefresh{}, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "unknown_rates"}
	}

	req, _, ok := cloneImmutableCheckpointPrefix(f.prefix.Request)
	if !ok {
		return preparedRefresh{}, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "invalid_checkpoint_prefix"}
	}
	req.MaxTokens = 0
	req.Debug.Purpose = modelcall.DispatchPurposeRefresh
	req.Debug.ProducerKind = modelcall.ProducerRefresh
	req.Debug.SessionID = f.key.sessionID
	// Preserve only the originating agent identity (never raw prompt sources) so
	// downstream scope, eligibility, screening, and dispatch hooks resolve the
	// exact originating agent even when multiple agents share one AgentType.
	req.Provenance = &modelcall.PromptProvenance{AgentID: f.key.agentID}
	if eligible, reason := m.hooks.CheckEligibility(req); !eligible {
		return preparedRefresh{}, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: reason}
	}
	if reason := m.validateRefreshWirePayload(req); reason != "" {
		return preparedRefresh{}, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: reason}
	}

	// Resolve the single authoritative admission pricing basis FIRST using
	// inclusive checkpoint + framing token demand (for accurate tier selection)
	// and fail closed on unavailable/unpriced live pricing.
	admittedRate, admittedSource, admittedAsOf, pricingOK := captureAdmissionPricingBasis(ctx, m.hooks.Tracker, f.prefix)
	if !pricingOK {
		return preparedRefresh{}, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "pricing_unavailable"}
	}
	hitCost, fgSavings, missCost, econOK := computeAdmittedEconomics(admittedRate, f.prefix)
	if !econOK {
		return preparedRefresh{}, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "pricing_unavailable"}
	}
	if fgSavings <= 0 || f.cumSpend+hitCost >= fgSavings {
		return preparedRefresh{}, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "break_even_exceeded"}
	}
	if err := m.hooks.Screen(ctx, req); err != nil {
		return preparedRefresh{}, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "screening_failed"}
	}

	return preparedRefresh{
		req:            req,
		admittedRate:   admittedRate,
		admittedSource: admittedSource,
		admittedAsOf:   admittedAsOf,
		missCost:       missCost,
	}, nil
}

func (m *Manager) validateRefreshWirePayload(req modelcall.CompletionRequest) string {
	if m.hooks.ValidateWirePayload == nil {
		return ""
	}
	wireBytes, err := m.hooks.ValidateWirePayload(req)
	if err != nil {
		return "wire_payload_invalid"
	}
	if m.hooks.MaxRequestBytes > 0 && wireBytes > m.hooks.MaxRequestBytes {
		return "wire_payload_exceeds_limit"
	}
	return ""
}

// reverifyPostAdmission re-checks every admission condition immediately before
// send, because each may change while the refresh is prepared: lease
// ownership, live scope, eligibility, cancellation, TTL expiry, 1h horizon,
// spend headroom, and pricing basis.
func (m *Manager) reverifyPostAdmission(
	ctx context.Context,
	f stepFlight,
	prep preparedRefresh,
	reservedHeadroom bool,
) (time.Time, func(), bool, *RefreshOutcome) {
	if !m.stillOwnsFlight(f.key, f.lease.LeaseID, f.gen) || ctx.Err() != nil {
		return time.Time{}, nil, false, &RefreshOutcome{Suppressed: true, Reason: "superseded_before_send"}
	}
	postAdmitNow := m.now()
	if !postAdmitNow.Before(f.expiry) {
		return time.Time{}, nil, true, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "prefix_expired_after_admission"}
	}
	if !postAdmitNow.Before(f.horizon) {
		return time.Time{}, nil, true, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "horizon_reached_after_admission"}
	}
	if m.verifyLiveScope(f.key.sessionID, f.key.agentID, f.prefix.Scope) != f.prefix.Scope {
		return time.Time{}, nil, true, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "scope_changed_after_admission"}
	}
	if eligible, reason := m.hooks.CheckEligibility(prep.req); !eligible {
		return time.Time{}, nil, true, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: reason}
	}
	if reason := m.validateRefreshWirePayload(prep.req); reason != "" {
		return time.Time{}, nil, true, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: reason}
	}

	var postRel func()
	postSettings, postSpend := m.hooks.SpendSettings(f.key.sessionID)
	if postSettings.EnforceCeiling {
		if postSettings.CeilingNanoUSD <= 0 || postSpend+prep.missCost > postSettings.CeilingNanoUSD {
			return time.Time{}, nil, true, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "insufficient_spend_headroom_after_admission"}
		}
		if !reservedHeadroom {
			rel, reserved := m.hooks.ReserveHeadroom(f.key.sessionID, prep.missCost)
			if !reserved {
				return time.Time{}, nil, true, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "headroom_reservation_refused_after_admission"}
			}
			postRel = rel
		}
	}

	postRate, _, _, postPricingOK := captureAdmissionPricingBasis(ctx, m.hooks.Tracker, f.prefix)
	if !postPricingOK {
		return time.Time{}, postRel, true, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "pricing_unavailable"}
	}
	if !pricingRatesEqual(prep.admittedRate, postRate) {
		return time.Time{}, postRel, true, &RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "pricing_changed_after_admission"}
	}
	return postAdmitNow, postRel, false, nil
}

func (m *Manager) dispatchAndSettle(ctx context.Context, f stepFlight, prep preparedRefresh, startedAt time.Time) RefreshOutcome {
	settleCtx := context.WithoutCancel(ctx)
	callID := fmt.Sprintf("refresh-%s-%d", f.lease.LeaseID, m.callSeq.Add(1))
	prep.req.Debug.CallID = callID
	if err := m.hooks.Ledger.BeginCall(settleCtx, cost.UsageEvent{
		ID:              callID,
		SessionID:       f.key.sessionID,
		ParentSessionID: f.prefix.Scope.ParentSessionID,
		ProjectID:       f.prefix.Scope.ProjectID,
		ProviderID:      f.prefix.Scope.ProviderID,
		Model:           f.prefix.Scope.Model,
		Caller:          cost.CallerCacheRefresh,
		StartedAt:       startedAt,
	}); err != nil {
		m.cleanupFlight(f, true)
		return RefreshOutcome{Suppressed: true, EndedForPark: true, Reason: "ledger_begin_failed"}
	}

	res := m.hooks.Dispatch(ctx, prep.req)

	// Settlement ALWAYS runs on context.WithoutCancel(ctx) so an accepted call
	// never loses cost accounting on foreground cancellation. Price actual
	// reported usage strictly against the admission pricing basis captured
	// before dispatch (never re-querying live tariffs after dispatch).
	if res.Deferred {
		_ = m.hooks.Ledger.VoidCall(settleCtx, callID)
		m.cleanupFlight(f, false)
		return RefreshOutcome{Suppressed: true, Reason: "admission_closed", CallID: callID}
	}
	if !res.Accepted {
		_ = m.hooks.Ledger.VoidCall(settleCtx, callID)
		m.cleanupFlight(f, true)
		return RefreshOutcome{Attempted: true, EndedForPark: true, Reason: "dispatch_not_accepted", CallID: callID}
	}
	if res.Err != nil || !res.Usage.Reported() || res.Usage.Incomplete {
		_ = m.hooks.Ledger.MarkCallUnknown(settleCtx, callID)
		m.cleanupFlight(f, true)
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
	settledEst := cost.ApplyRate(prep.admittedRate, actualTokenUsage)
	estNano, cacheSavingsNano, convErr := settledEst.NanoUSD()
	var actualCostNano int64
	if estNano != nil {
		actualCostNano = *estNano
	}
	pricingUncertain := convErr != nil || settledEst.Unpriced || settledEst.UnpricedTokens > 0 || settledEst.RateSnapshot == nil

	usageEvt := cost.UsageEvent{
		ID:                         callID,
		CallCount:                  1,
		SessionID:                  f.key.sessionID,
		ParentSessionID:            f.prefix.Scope.ParentSessionID,
		ProjectID:                  f.prefix.Scope.ProjectID,
		ProviderID:                 f.prefix.Scope.ProviderID,
		Model:                      f.prefix.Scope.Model,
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
		PricingSource:              prep.admittedSource,
		PricedAsOf:                 prep.admittedAsOf,
		UnpricedTokens:             settledEst.UnpricedTokens,
		UnpricedCacheTokens:        settledEst.UnpricedCacheTokens,
		Unpriced:                   settledEst.Unpriced || convErr != nil,
	}
	if err := m.hooks.Tracker.RecordUsage(settleCtx, usageEvt); err != nil {
		// Honor accounting failure: preserve uncertain settlement via MarkCallUnknown
		// and end refreshes for this park without retrying an accepted send.
		_ = m.hooks.Ledger.MarkCallUnknown(settleCtx, callID)
		m.cleanupFlight(f, true)
		return RefreshOutcome{
			Attempted: true, Succeeded: false, EndedForPark: true,
			Reason: "accounting_failed", CallID: callID, Usage: res.Usage, CostNanoUSD: actualCostNano,
		}
	}
	if pricingUncertain {
		m.cleanupFlight(f, true)
		return RefreshOutcome{
			Attempted: true, Succeeded: false, EndedForPark: true,
			Reason: "pricing_uncertain", CallID: callID, Usage: res.Usage, CostNanoUSD: actualCostNano,
		}
	}
	if res.Usage.CacheReadInputTokens < f.prefix.TotalCheckpointTokens() {
		m.cleanupFlight(f, true)
		return RefreshOutcome{
			Attempted: true, Succeeded: false, EndedForPark: true,
			Reason: "provider_cache_miss", CallID: callID, Usage: res.Usage, CostNanoUSD: actualCostNano,
		}
	}

	// Commit refresh start time and cumulative spend ONLY if this exact lease
	// & flight generation is still active (a canceled response cannot settle another lease).
	m.mu.Lock()
	if cur, exists := m.parks[f.key]; exists && cur.inFlightGen == f.gen && cur.lease.LeaseID == f.lease.LeaseID && !cur.disabled {
		cur.lastRefreshStartedAt = startedAt
		cur.cumulativeSpendNano += actualCostNano
		cur.inFlight = false
		cur.inFlightCancel = nil
	}
	m.mu.Unlock()
	f.cancel()

	return RefreshOutcome{
		Attempted:   true,
		Succeeded:   true,
		CallID:      callID,
		Usage:       res.Usage,
		CostNanoUSD: actualCostNano,
	}
}
