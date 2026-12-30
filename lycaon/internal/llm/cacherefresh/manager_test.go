package cacherefresh

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/pricing"
	"github.com/lycaon/lycaon/pkg/api"
)

type manualClock struct {
	mu  sync.Mutex
	now time.Time
}

func newManualClock(t time.Time) *manualClock { return &manualClock{now: t} }
func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}
func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type fakeLedgerTracker struct {
	mu        sync.Mutex
	beginErr  error
	recordErr error
	begun     []string
	recorded  []cost.UsageEvent
	unknown   []string
	voided    []string
}

func (f *fakeLedgerTracker) BeginCall(_ context.Context, evt cost.UsageEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.beginErr != nil {
		return f.beginErr
	}
	f.begun = append(f.begun, evt.ID)
	return nil
}
func (f *fakeLedgerTracker) MarkCallUnknown(_ context.Context, callID string) error {
	f.mu.Lock()
	f.unknown = append(f.unknown, callID)
	f.mu.Unlock()
	return nil
}
func (f *fakeLedgerTracker) VoidCall(_ context.Context, callID string) error {
	f.mu.Lock()
	f.voided = append(f.voided, callID)
	f.mu.Unlock()
	return nil
}
func (f *fakeLedgerTracker) RecordUsage(_ context.Context, evt cost.UsageEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recordErr != nil {
		return f.recordErr
	}
	f.recorded = append(f.recorded, evt)
	return nil
}
func (f *fakeLedgerTracker) Estimate(_ context.Context, _, _ string, usage cost.TokenUsage) (cost.CostEstimate, error) {
	in := 0.003
	out := 0.015
	read := 0.0003
	w5m := 0.00375
	w1h := 0.006
	est := cost.ApplyRate(pricing.Rate{
		InputPer1K:        &in,
		OutputPer1K:       &out,
		CacheReadPer1K:    &read,
		CacheWritePer1K:   &w5m,
		CacheWrite1HPer1K: &w1h,
	}, usage)
	est.PricingSource = "fixture"
	return est, nil
}
func (f *fakeLedgerTracker) Summary(context.Context, api.CostScope, string, string) (api.CostSummary, error) {
	return api.CostSummary{}, nil
}
func (f *fakeLedgerTracker) ProjectReport(context.Context, string, cost.ReportQuery) (api.ProjectCostReport, error) {
	return api.ProjectCostReport{}, nil
}
func (f *fakeLedgerTracker) ClaimSpendWarning(context.Context, string, float64) (bool, error) {
	return false, nil
}
func (f *fakeLedgerTracker) ClearSpendWarning(context.Context, string) error { return nil }

func baseScope() ScopeFingerprint {
	return ScopeFingerprint{
		ProviderID:     "anthropic",
		Model:          "claude-sonnet-4-6",
		CacheNamespace: "ns-1",
		Route:          "https://api.anthropic.com",
		Credential:     "cred-1",
		Policy:         "pol-1",
		Controls:       "ctrl-1",
		Lineage:        "lin-1",
	}
}

func baseRates() RateSpec {
	return RateSpec{
		Known:                    true,
		BaseInputNanoPerToken:    3000, // $3.00/M
		CacheReadNanoPerToken:    300,  // $0.30/M (0.1x)
		CacheWrite5MNanoPerToken: 3750, // $3.75/M (1.25x)
		CacheWrite1HNanoPerToken: 6000, // $6.00/M (2.0x)
	}
}

func baseCandidate(origin time.Time) CandidatePrefix {
	return CandidatePrefix{
		SessionID:                "sess-1",
		AgentID:                  "coord",
		OriginStartedAt:          origin,
		HistoryTTL:               5 * time.Minute,
		StandingCheckpointTokens: 4000,
		HistoryDeltaTokens:       6000,
		FramingUncachedTokens:    100,
		Scope:                    baseScope(),
		OriginUsage: modelcall.TokenUsage{
			Present:                    true,
			PromptTokens:               10200,
			CacheCreationInputTokens:   10000,
			CacheCreation1HInputTokens: 4000,
		},
		Rates: baseRates(),
		Request: modelcall.CompletionRequest{
			Model: "claude-sonnet-4-6",
			Messages: []api.Message{
				{Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
				{Role: api.MessageRoleUser, Content: "history", PromptCacheBreakpoint: api.PromptCacheTierHistory},
				{Role: api.MessageRoleSystem, Content: "volatile tail must be stripped"},
			},
		},
	}
}

func completeHooks(ledger *fakeLedgerTracker, dispatch func(context.Context, modelcall.CompletionRequest) DispatchResult) Hooks {
	if ledger == nil {
		ledger = &fakeLedgerTracker{}
	}
	return Hooks{
		CheckEligibility: func(modelcall.CompletionRequest) (bool, string) { return true, "" },
		CurrentScope:     func(string, string) ScopeFingerprint { return baseScope() },
		Screen:           func(context.Context, modelcall.CompletionRequest) error { return nil },
		TryAdmit:         func(context.Context, string, string) (func(), bool) { return func() {}, true },
		SpendSettings: func(string) (SpendSettings, int64) {
			return SpendSettings{EnforceCeiling: true, CeilingNanoUSD: 1_000_000_000}, 0
		},
		ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
		Ledger:          ledger,
		Tracker:         ledger,
		Dispatch:        dispatch,
	}
}

func TestCacheRefreshImmutableCopyFailClosedAndLargeStandingBreakEven(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	t.Run("RecordForegroundSuccess deep-copies prefix, strips volatile tail, and checks actual bytes", func(t *testing.T) {
		clk := newManualClock(t0)
		var capturedReq modelcall.CompletionRequest
		hooks := completeHooks(nil, func(_ context.Context, req modelcall.CompletionRequest) DispatchResult {
			capturedReq = req
			return DispatchResult{Accepted: true, Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10100, CacheReadInputTokens: 10000}}
		})
		hooks.MaxRequestBytes = 10_000
		m := NewManager(clk, hooks)

		cand := baseCandidate(t0)
		if !m.RecordForegroundSuccess(cand) {
			t.Fatal("expected handoff accepted")
		}
		// Mutate caller's slice after recording: retained copy must remain immutable.
		cand.Request.Messages[0].Content = "MUTATED_BY_CALLER"

		m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L1", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
		clk.Advance(4*time.Minute + 30*time.Second)
		out := m.Step(context.Background(), "sess-1", "coord")
		if !out.Succeeded {
			t.Fatalf("expected refresh success, got %+v", out)
		}
		if len(capturedReq.Messages) != 2 {
			t.Fatalf("expected volatile tail stripped (2 messages through history checkpoint), got %d", len(capturedReq.Messages))
		}
		if capturedReq.Messages[0].Content != "standing" {
			t.Fatalf("caller mutation leaked into retained prefix: %q", capturedReq.Messages[0].Content)
		}

		// Oversized actual bytes rejected even when RequestByteSize is 0.
		huge := baseCandidate(clk.Now())
		huge.Request.Messages[1].Content = strings.Repeat("x", 12_000)
		if m.RecordForegroundSuccess(huge) {
			t.Fatal("oversized actual prefix must be rejected by MaxRequestBytes")
		}
	})

	t.Run("large warm standing prefix with tiny history delta stops immediately on break-even", func(t *testing.T) {
		clk := newManualClock(t0)
		sends := 0
		hooks := completeHooks(nil, func(context.Context, modelcall.CompletionRequest) DispatchResult {
			sends++
			return DispatchResult{Accepted: true}
		})
		m := NewManager(clk, hooks)
		cand := baseCandidate(t0)
		cand.StandingCheckpointTokens = 50_000
		cand.HistoryDeltaTokens = 500
		cand.OriginUsage = modelcall.TokenUsage{Present: true, PromptTokens: 50_600, CacheReadInputTokens: 50_000, CacheCreationInputTokens: 500}
		if !m.RecordForegroundSuccess(cand) {
			t.Fatal("expected handoff accepted")
		}
		m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L1", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
		clk.Advance(4*time.Minute + 30*time.Second)
		out := m.Step(context.Background(), "sess-1", "coord")
		// hitCost = 50,500 * 300 + 100 * 3000 = 15,450,000 nanoUSD.
		// fgSavings (history delta only!) = 500 * (3750 - 300) = 1,725,000 nanoUSD.
		// hitCost >= fgSavings -> must suppress immediately with 0 sends!
		if !out.Suppressed || !out.EndedForPark || out.Reason != "break_even_exceeded" || sends != 0 {
			t.Fatalf("expected immediate break_even_exceeded with 0 sends, got %+v sends=%d", out, sends)
		}
	})

	t.Run("missing critical hooks and BeginCall error fail closed before send", func(t *testing.T) {
		clk := newManualClock(t0)
		mMissing := NewManager(clk, Hooks{})
		mMissing.RecordForegroundSuccess(baseCandidate(t0))
		mMissing.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L1", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
		clk.Advance(4*time.Minute + 30*time.Second)
		if out := mMissing.Step(context.Background(), "sess-1", "coord"); !out.Suppressed || !strings.HasPrefix(out.Reason, "missing_hook:") {
			t.Fatalf("expected fail-closed missing_hook, got %+v", out)
		}

		ledger := &fakeLedgerTracker{beginErr: errors.New("db locked")}
		sends := 0
		hooks := completeHooks(ledger, func(context.Context, modelcall.CompletionRequest) DispatchResult {
			sends++
			return DispatchResult{Accepted: true}
		})
		mErr := NewManager(clk, hooks)
		mErr.RecordForegroundSuccess(baseCandidate(clk.Now()))
		mErr.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L2", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
		clk.Advance(4*time.Minute + 30*time.Second)
		if out := mErr.Step(context.Background(), "sess-1", "coord"); !out.Suppressed || out.Reason != "ledger_begin_failed" || sends != 0 {
			t.Fatalf("expected ledger_begin_failed with 0 sends, got %+v sends=%d", out, sends)
		}
	})

	t.Run("scope change and clock expiry inside admission barrier suppress before send", func(t *testing.T) {
		clk := newManualClock(t0)
		curScope := baseScope()
		sends := 0
		hooks := completeHooks(nil, func(context.Context, modelcall.CompletionRequest) DispatchResult {
			sends++
			return DispatchResult{Accepted: true}
		})
		hooks.CurrentScope = func(string, string) ScopeFingerprint { return curScope }
		hooks.TryAdmit = func(context.Context, string, string) (func(), bool) {
			// Policy/credential rotates while acquiring admission!
			curScope.Policy = "pol-2"
			return func() {}, true
		}
		m := NewManager(clk, hooks)
		m.RecordForegroundSuccess(baseCandidate(t0))
		m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L1", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
		clk.Advance(4*time.Minute + 30*time.Second)
		if out := m.Step(context.Background(), "sess-1", "coord"); out.Reason != "scope_changed_after_admission" || sends != 0 {
			t.Fatalf("expected scope_changed_after_admission with 0 sends, got %+v sends=%d", out, sends)
		}

		// Now test clock expiring inside admission barrier.
		clk2 := newManualClock(t0)
		hooks2 := completeHooks(nil, func(context.Context, modelcall.CompletionRequest) DispatchResult {
			sends++
			return DispatchResult{Accepted: true}
		})
		hooks2.TryAdmit = func(context.Context, string, string) (func(), bool) {
			clk2.Advance(35 * time.Second) // pushes past 5m00s TTL
			return func() {}, true
		}
		m2 := NewManager(clk2, hooks2)
		m2.RecordForegroundSuccess(baseCandidate(t0))
		m2.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L2", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
		clk2.Advance(4*time.Minute + 30*time.Second)
		if out := m2.Step(context.Background(), "sess-1", "coord"); out.Reason != "prefix_expired_after_admission" || sends != 0 {
			t.Fatalf("expected prefix_expired_after_admission with 0 sends, got %+v sends=%d", out, sends)
		}
	})

	t.Run("1h/5m full-miss headroom reservation and proactive handoff sweep", func(t *testing.T) {
		clk := newManualClock(t0)
		var reservedMiss int64
		hooks := completeHooks(nil, func(context.Context, modelcall.CompletionRequest) DispatchResult {
			return DispatchResult{Accepted: true, Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10100, CacheReadInputTokens: 10000}}
		})
		hooks.ReserveHeadroom = func(_ string, miss int64) (func(), bool) {
			reservedMiss = miss
			return func() {}, true
		}
		m := NewManager(clk, hooks)
		m.RecordForegroundSuccess(baseCandidate(t0))
		m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L1", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
		clk.Advance(4*time.Minute + 30*time.Second)
		if out := m.Step(context.Background(), "sess-1", "coord"); !out.Succeeded {
			t.Fatalf("expected success, got %+v", out)
		}
		// Full miss = 4000*6000 (1h) + 6000*3750 (5m) + 100*3000 (framing) = 24M + 22.5M + 0.3M = 46,800,000.
		if reservedMiss != 46_800_000 {
			t.Fatalf("reserved miss headroom = %d, want 46800000 (separate 1h + 5m + framing)", reservedMiss)
		}

		// Proactive handoff expiration sweep.
		m.RecordForegroundSuccess(baseCandidate(clk.Now()))
		clk.Advance(DefaultHandoffTTL + time.Second)
		if removed := m.SweepExpiredHandoffs(); removed != 1 || m.HasHandoff("sess-1", "coord") {
			t.Fatalf("expected expired handoff swept, removed=%d", removed)
		}
	})
}

func TestCacheRefreshInFlightRaceAndAnthropicIncompatibility(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clk := newManualClock(t0)
	ledger := &fakeLedgerTracker{}
	inDispatch := make(chan struct{})
	releaseDispatch := make(chan struct{})
	var acceptedCount atomic.Int32

	hooks := completeHooks(ledger, func(ctx context.Context, req modelcall.CompletionRequest) DispatchResult {
		close(inDispatch)
		<-releaseDispatch
		acceptedCount.Add(1)
		return DispatchResult{
			Accepted: true,
			Usage:    modelcall.TokenUsage{Present: true, PromptTokens: 10100, CacheReadInputTokens: 10000},
		}
	})
	m := NewManager(clk, hooks)
	m.RecordForegroundSuccess(baseCandidate(t0))
	m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L-old", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
	clk.Advance(4*time.Minute + 30*time.Second)

	done := make(chan RefreshOutcome, 1)
	go func() {
		done <- m.Step(context.Background(), "sess-1", "coord")
	}()
	<-inDispatch

	// Foreground resumes immediately without joining refresh response, cancels old lease,
	// and establishes a new lease L-new.
	m.CancelForForeground("sess-1", "coord")
	newOrigin := clk.Now().Add(5 * time.Second)
	clk.Advance(5 * time.Second)
	m.RecordForegroundSuccess(baseCandidate(newOrigin))
	if !m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L-new", Triggers: []WaitTriggerKind{TriggerLocalProcess}}) {
		t.Fatal("expected L-new to park cleanly")
	}

	close(releaseDispatch)
	<-done

	if acceptedCount.Load() != 1 || len(ledger.recorded) != 1 {
		t.Fatalf("accepted call must be settled once even on cancellation: accepted=%d recorded=%d", acceptedCount.Load(), len(ledger.recorded))
	}
	due, _, ok := m.NextDeadline("sess-1", "coord")
	if !ok || !due.Equal(newOrigin.Add(5*time.Minute-DefaultRefreshLeadTime)) {
		t.Fatalf("old canceled response mutated L-new deadline: due=%v ok=%v", due, ok)
	}

	// Enabled thinking incompatible with max_tokens=0 on real Anthropic provider.
	p := anthropic.New("anthropic", "http://127.0.0.1:1", "k", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).
		WithPromptCache(providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheExplicitBreakpoints})
	budget := 2048
	incompatReq := baseCandidate(t0).Request
	incompatReq.ThinkingOverride = &modelcall.ThinkingOverride{BudgetTokens: &budget}
	incompatReq.ThinkingOverrideStyle = modelinfo.ThinkStyleBudgetTokens
	if ok, reason := p.CheckRefreshEligibility(incompatReq); ok || reason != "enabled_thinking_incompatible_with_zero_max_tokens" {
		t.Fatalf("expected enabled thinking incompatible, got ok=%v reason=%q", ok, reason)
	}

	// Failed RecordUsage must mark uncertain settlement via MarkCallUnknown and
	// end refreshes for the park without retrying an accepted send.
	failLedger := &fakeLedgerTracker{recordErr: errors.New("cost db write failed")}
	failSends := 0
	mFail := NewManager(clk, completeHooks(failLedger, func(context.Context, modelcall.CompletionRequest) DispatchResult {
		failSends++
		return DispatchResult{Accepted: true, Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10100, CacheReadInputTokens: 10000}}
	}))
	mFail.RecordForegroundSuccess(baseCandidate(clk.Now()))
	mFail.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L-acct", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
	clk.Advance(4*time.Minute + 30*time.Second)
	outFail := mFail.Step(context.Background(), "sess-1", "coord")
	if outFail.Succeeded || !outFail.EndedForPark || outFail.Reason != "accounting_failed" || failSends != 1 || len(failLedger.unknown) != 1 {
		t.Fatalf("RecordUsage failure must mark unknown and end park without retry: out=%+v sends=%d unknown=%v", outFail, failSends, failLedger.unknown)
	}
}

func TestCacheRefreshPreservesExactInt64AndReasoningAndConcurrentSchedulerStop(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	t.Run("deep clone preserves ModelReasoning and exact 64-bit integer without caller aliasing", func(t *testing.T) {
		clk := newManualClock(t0)
		var captured modelcall.CompletionRequest
		m := NewManager(clk, completeHooks(nil, func(_ context.Context, req modelcall.CompletionRequest) DispatchResult {
			captured = req
			return DispatchResult{Accepted: true, Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10100, CacheReadInputTokens: 10000}}
		}))
		const exactInt int64 = 9007199254740993
		cand := baseCandidate(t0)
		cand.Request.Messages = []api.Message{
			{Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{
				Role:           api.MessageRoleAssistant,
				Content:        "calling tool",
				ModelReasoning: &api.ModelReasoning{ProviderID: "anthropic", Model: "claude-sonnet-4-6", Text: "trace", Details: []json.RawMessage{json.RawMessage(`{"type":"thinking","thinking":"x","signature":"sig"}`)}},
				ToolCalls:      []api.ToolCall{{ID: "tc1", Name: "calc", Args: map[string]any{"big": exactInt}}},
			},
			{Role: api.MessageRoleUser, Content: "history", PromptCacheBreakpoint: api.PromptCacheTierHistory},
		}
		if !m.RecordForegroundSuccess(cand) {
			t.Fatal("expected handoff accepted")
		}
		// Mutate caller's nested map and reasoning slice after handoff.
		cand.Request.Messages[1].ToolCalls[0].Args["big"] = int64(0)
		cand.Request.Messages[1].ModelReasoning.Text = "MUTATED"

		m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L1", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
		clk.Advance(4*time.Minute + 30*time.Second)
		if out := m.Step(context.Background(), "sess-1", "coord"); !out.Succeeded {
			t.Fatalf("refresh failed: %+v", out)
		}
		gotInt, ok := captured.Messages[1].ToolCalls[0].Args["big"].(int64)
		if !ok || gotInt != exactInt {
			t.Fatalf("exact int64 lost or mutated: got %T(%v), want int64(%d)", captured.Messages[1].ToolCalls[0].Args["big"], captured.Messages[1].ToolCalls[0].Args["big"], exactInt)
		}
		if captured.Messages[1].ModelReasoning == nil || captured.Messages[1].ModelReasoning.Text != "trace" {
			t.Fatalf("ModelReasoning dropped or mutated: %+v", captured.Messages[1].ModelReasoning)
		}
	})

	t.Run("blocked agent A does not starve due agent B and Stop exits idle scheduler", func(t *testing.T) {
		clk := newManualClock(t0)
		aEntered := make(chan struct{})
		bEntered := make(chan struct{})
		releaseBoth := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(releaseBoth) }) }
		t.Cleanup(unblock)

		hooks := completeHooks(nil, func(_ context.Context, req modelcall.CompletionRequest) DispatchResult {
			switch req.Debug.SessionID {
			case "sess-A":
				close(aEntered)
				<-releaseBoth
			case "sess-B":
				close(bEntered)
				<-releaseBoth
			}
			return DispatchResult{Accepted: true, Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10100, CacheReadInputTokens: 10000}}
		})
		m := NewManager(clk, hooks)
		candA := baseCandidate(t0)
		candA.SessionID = "sess-A"
		candB := baseCandidate(t0)
		candB.SessionID = "sess-B"
		m.RecordForegroundSuccess(candA)
		m.RecordForegroundSuccess(candB)
		m.TransferToPark(Lease{SessionID: "sess-A", AgentID: "coord", LeaseID: "LA", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
		m.TransferToPark(Lease{SessionID: "sess-B", AgentID: "coord", LeaseID: "LB", Triggers: []WaitTriggerKind{TriggerLocalProcess}})

		clk.Advance(4*time.Minute + 30*time.Second)
		runCtx, cancelRun := context.WithCancel(context.Background())
		ticks := make(chan time.Time, 1)
		runDone := m.StartScheduler(runCtx, ticks)
		ticks <- clk.Now()

		// Both A and B must enter dispatch concurrently before either returns.
		select {
		case <-aEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for agent A to enter dispatch")
		}
		select {
		case <-bEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("blocked agent A prevented concurrent dispatch of due agent B")
		}
		unblock()
		cancelRun()
		select {
		case <-runDone:
		case <-time.After(2 * time.Second):
			t.Fatal("scheduler did not exit after cancel")
		}

		// Stop must exit StartScheduler promptly even when tickCh never sends.
		idleTicks := make(chan time.Time)
		schedDone := m.StartScheduler(context.Background(), idleTicks)
		m.Stop()
		select {
		case <-schedDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Stop did not exit scheduler on idle tick channel")
		}
	})
}

func TestCacheRefreshCeilingLoweredAtAdmissionBarrierSendsZero(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clk := newManualClock(t0)

	var sends atomic.Int32
	var mu sync.Mutex
	ceilingNano := int64(1_000_000_000) // $1.00 initially (enough for full miss)

	ledger := &fakeLedgerTracker{}
	hooks := completeHooks(ledger, func(_ context.Context, _ modelcall.CompletionRequest) DispatchResult {
		sends.Add(1)
		return DispatchResult{Accepted: true, Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10100, CacheReadInputTokens: 10000}}
	})
	hooks.SpendSettings = func(string) (SpendSettings, int64) {
		mu.Lock()
		defer mu.Unlock()
		return SpendSettings{EnforceCeiling: true, CeilingNanoUSD: ceilingNano}, 0
	}
	hooks.TryAdmit = func(context.Context, string, string) (func(), bool) {
		// Lower the ceiling while waiting at admission below full-miss cost.
		mu.Lock()
		ceilingNano = 100
		mu.Unlock()
		return func() {}, true
	}

	m := NewManager(clk, hooks)
	if !m.RecordForegroundSuccess(baseCandidate(t0)) {
		t.Fatal("expected foreground handoff accepted")
	}
	if !m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L-ceil", Triggers: []WaitTriggerKind{TriggerLocalProcess}}) {
		t.Fatal("expected park transfer")
	}

	clk.Advance(4*time.Minute + 35*time.Second)
	out := m.Step(context.Background(), "sess-1", "coord")
	if !out.Suppressed || !out.EndedForPark || out.Reason != "insufficient_spend_headroom_after_admission" {
		t.Fatalf("expected insufficient_spend_headroom_after_admission, got %+v", out)
	}
	if sends.Load() != 0 || len(ledger.begun) != 0 {
		t.Fatalf("expected 0 sends and 0 ledger begins when ceiling lowered at admission, got sends=%d begun=%d", sends.Load(), len(ledger.begun))
	}
}
