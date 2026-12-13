package cacherefresh

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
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
	mu       sync.Mutex
	begun    []string
	recorded []cost.UsageEvent
	unknown  []string
	voided   []string
}

func (f *fakeLedgerTracker) BeginCall(_ context.Context, evt cost.UsageEvent) error {
	f.mu.Lock()
	f.begun = append(f.begun, evt.ID)
	f.mu.Unlock()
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
	f.recorded = append(f.recorded, evt)
	f.mu.Unlock()
	return nil
}
func (f *fakeLedgerTracker) Estimate(context.Context, string, string, cost.TokenUsage) (cost.CostEstimate, error) {
	return cost.CostEstimate{}, nil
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
		Known:                  true,
		BaseInputNanoPerToken:  3000, // $3/M
		CacheReadNanoPerToken:  300,  // $0.30/M (0.1x)
		CacheWriteNanoPerToken: 3750, // $3.75/M (1.25x)
	}
}

func baseCandidate(origin time.Time) CandidatePrefix {
	return CandidatePrefix{
		SessionID:               "sess-1",
		AgentID:                 "coord",
		OriginStartedAt:         origin,
		HistoryTTL:              5 * time.Minute,
		HistoryCheckpointTokens: 10000,
		FramingUncachedTokens:   100,
		RequestByteSize:         40000,
		Scope:                   baseScope(),
		OriginUsage: modelcall.TokenUsage{
			Present:                  true,
			PromptTokens:             10200,
			CacheCreationInputTokens: 10000,
		},
		Rates: baseRates(),
		Request: modelcall.CompletionRequest{
			Model: "claude-sonnet-4-6",
			Messages: []api.Message{
				{Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
				{Role: api.MessageRoleUser, Content: "history", PromptCacheBreakpoint: api.PromptCacheTierHistory},
			},
		},
	}
}

func TestCacheRefreshClockScenariosEarly445TenMinAgedAndExpiry(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	t.Run("early close before 4m30s sends zero", func(t *testing.T) {
		clk := newManualClock(t0)
		sends := 0
		m := NewManager(clk, Hooks{
			CurrentScope: func(string, string) ScopeFingerprint { return baseScope() },
			Dispatch: func(context.Context, modelcall.CompletionRequest) DispatchResult {
				sends++
				return DispatchResult{Accepted: true, Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10100, CacheReadInputTokens: 10000}}
			},
		})
		if !m.RecordForegroundSuccess(baseCandidate(t0)) {
			t.Fatal("expected handoff accepted")
		}
		if !m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L1", Triggers: []WaitTriggerKind{TriggerLocalProcess}}) {
			t.Fatal("expected park transfer")
		}
		clk.Advance(4 * time.Minute)
		out := m.Step(context.Background(), "sess-1", "coord")
		if !out.Suppressed || out.Reason != "not_due_yet" || sends != 0 {
			t.Fatalf("expected suppressed not_due_yet with 0 sends, got %+v sends=%d", out, sends)
		}
		m.SettleLease("sess-1", "coord", "L1")
		if m.HasActivePark("sess-1", "coord") {
			t.Fatal("expected park released on settlement")
		}
	})

	t.Run("4m45s close sends one refresh", func(t *testing.T) {
		clk := newManualClock(t0)
		ledger := &fakeLedgerTracker{}
		sends := 0
		m := NewManager(clk, Hooks{
			CurrentScope: func(string, string) ScopeFingerprint { return baseScope() },
			Ledger:       ledger,
			Tracker:      ledger,
			Dispatch: func(_ context.Context, req modelcall.CompletionRequest) DispatchResult {
				sends++
				if req.MaxTokens != 0 || !req.IsCacheRefresh() {
					t.Errorf("expected max_tokens=0 refresh request, got max_tokens=%d purpose=%q", req.MaxTokens, req.Debug.Purpose)
				}
				return DispatchResult{Accepted: true, Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10100, CacheReadInputTokens: 10000}}
			},
		})
		m.RecordForegroundSuccess(baseCandidate(t0))
		m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L1", Triggers: []WaitTriggerKind{TriggerSessionProgram}})
		clk.Advance(4*time.Minute + 45*time.Second)
		out := m.Step(context.Background(), "sess-1", "coord")
		if !out.Succeeded || sends != 1 || len(ledger.recorded) != 1 {
			t.Fatalf("expected 1 successful refresh + 1 cost receipt, got %+v sends=%d recorded=%d", out, sends, len(ledger.recorded))
		}
	})

	t.Run("10-minute wait executes two refreshes and keeps cache warm for next foreground read", func(t *testing.T) {
		clk := newManualClock(t0)
		ledger := &fakeLedgerTracker{}
		m := NewManager(clk, Hooks{
			CurrentScope: func(string, string) ScopeFingerprint { return baseScope() },
			Ledger:       ledger,
			Tracker:      ledger,
			Dispatch: func(context.Context, modelcall.CompletionRequest) DispatchResult {
				return DispatchResult{Accepted: true, Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10100, CacheReadInputTokens: 10000}}
			},
		})
		m.RecordForegroundSuccess(baseCandidate(t0))
		m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L1", Triggers: []WaitTriggerKind{TriggerWorkerCompletion}})

		// First due at 4m30s
		clk.Advance(4*time.Minute + 30*time.Second)
		if out := m.Step(context.Background(), "sess-1", "coord"); !out.Succeeded {
			t.Fatalf("refresh 1 failed: %+v", out)
		}
		// Second due at 9m00s (4m30s after refresh 1 start)
		clk.Advance(4*time.Minute + 30*time.Second)
		if out := m.Step(context.Background(), "sess-1", "coord"); !out.Succeeded {
			t.Fatalf("refresh 2 failed: %+v", out)
		}
		// Foreground resumes at 10m00s (only 1m after refresh 2 -> warm!)
		clk.Advance(1 * time.Minute)
		m.CancelForForeground("sess-1", "coord")
		if len(ledger.recorded) != 2 || len(ledger.begun) != 2 {
			t.Fatalf("expected exactly 2 accounted calls, got begun=%d recorded=%d", len(ledger.begun), len(ledger.recorded))
		}
	})

	t.Run("already-aged prefix at 4m40s attempts immediately; at 5m00s expiry skips cold", func(t *testing.T) {
		clk := newManualClock(t0.Add(4*time.Minute + 40*time.Second))
		m := NewManager(clk, Hooks{
			CurrentScope: func(string, string) ScopeFingerprint { return baseScope() },
			Dispatch: func(context.Context, modelcall.CompletionRequest) DispatchResult {
				return DispatchResult{Accepted: true, Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10100, CacheReadInputTokens: 10000}}
			},
		})
		m.RecordForegroundSuccess(baseCandidate(t0))
		m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L1", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
		_, imm, ok := m.NextDeadline("sess-1", "coord")
		if !ok || !imm {
			t.Fatalf("expected immediate due attempt at 4m40s, got imm=%v ok=%v", imm, ok)
		}

		// Now test at exact expiry (5m00s): must skip and let foreground resume cold.
		clkExp := newManualClock(t0.Add(5 * time.Minute))
		sends := 0
		mExp := NewManager(clkExp, Hooks{
			CurrentScope: func(string, string) ScopeFingerprint { return baseScope() },
			Dispatch: func(context.Context, modelcall.CompletionRequest) DispatchResult {
				sends++
				return DispatchResult{Accepted: true}
			},
		})
		mExp.RecordForegroundSuccess(baseCandidate(t0))
		mExp.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L2", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
		out := mExp.Step(context.Background(), "sess-1", "coord")
		if !out.EndedForPark || out.Reason != "prefix_expired" || sends != 0 {
			t.Fatalf("expected prefix_expired with 0 sends, got %+v sends=%d", out, sends)
		}
	})
}

func TestCacheRefreshEligibilityHorizonBreakEvenSpendAndFailures(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	t.Run("mixed human external timer watch HTTP idle waits are ineligible", func(t *testing.T) {
		clk := newManualClock(t0)
		m := NewManager(clk, Hooks{})
		ineligible := [][]WaitTriggerKind{
			{TriggerGenericTimer},
			{TriggerWatch},
			{TriggerHTTPPortReadiness},
			{TriggerHumanApproval},
			{TriggerHumanQuestion},
			{TriggerIdleChat},
			{TriggerExternalWait},
			{TriggerLocalProcess, TriggerHumanApproval}, // mixed: one ineligible disqualifies!
		}
		for i, triggers := range ineligible {
			m.RecordForegroundSuccess(baseCandidate(t0))
			if m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L", Triggers: triggers}) {
				t.Fatalf("case %d (%v) must be ineligible", i, triggers)
			}
		}
	})

	t.Run("break-even stop applies even when spend ceiling enforcement is disabled", func(t *testing.T) {
		clk := newManualClock(t0)
		sends := 0
		m := NewManager(clk, Hooks{
			CurrentScope: func(string, string) ScopeFingerprint { return baseScope() },
			// Spend ceiling enforcement disabled, but break-even STILL stops!
			SpendSettings: func(string) (SpendSettings, int64) {
				return SpendSettings{EnforceCeiling: false, CeilingNanoUSD: 1}, 999999999
			},
			Dispatch: func(context.Context, modelcall.CompletionRequest) DispatchResult {
				sends++
				return DispatchResult{Accepted: true, Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10100, CacheReadInputTokens: 10000}}
			},
		})
		m.RecordForegroundSuccess(baseCandidate(t0))
		m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L1", Triggers: []WaitTriggerKind{TriggerLocalProcess}})

		var last RefreshOutcome
		for range 20 {
			clk.Advance(4*time.Minute + 30*time.Second)
			last = m.Step(context.Background(), "sess-1", "coord")
			if last.EndedForPark {
				break
			}
		}
		// Foreground savings = 10000*(3750-300) = 34,500,000 nanoUSD.
		// Each hit = 10000*300 + 100*3000 = 3,300,000 nanoUSD.
		// Max strictly favorable hits = 10 (33,000,000 < 34,500,000; 11th = 36,300,000 >= 34,500,000).
		if sends != 10 || last.Reason != "break_even_exceeded" {
			t.Fatalf("expected break-even stop after 10 sends, got sends=%d last=%+v", sends, last)
		}
	})

	t.Run("1h horizon stops strictly before 1 hour even if break-even still has room", func(t *testing.T) {
		clk := newManualClock(t0)
		rates := RateSpec{Known: true, BaseInputNanoPerToken: 3000, CacheReadNanoPerToken: 100, CacheWriteNanoPerToken: 10000}
		cand := baseCandidate(t0)
		cand.Rates = rates
		cand.HistoryTTL = 10 * time.Minute
		sends := 0
		m := NewManager(clk, Hooks{
			CurrentScope: func(string, string) ScopeFingerprint { return baseScope() },
			Dispatch: func(context.Context, modelcall.CompletionRequest) DispatchResult {
				sends++
				return DispatchResult{Accepted: true, Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10100, CacheReadInputTokens: 10000}}
			},
		})
		m.RecordForegroundSuccess(cand)
		m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L1", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
		for range 20 {
			due, _, ok := m.NextDeadline("sess-1", "coord")
			if !ok {
				break
			}
			clk.Advance(due.Sub(clk.Now()))
			out := m.Step(context.Background(), "sess-1", "coord")
			if !out.Succeeded {
				t.Fatalf("unexpected failure before horizon: %+v", out)
			}
		}
		if sends == 0 || !clk.Now().Before(t0.Add(time.Hour)) {
			t.Fatalf("expected refreshes strictly before 1h horizon, sends=%d last=%v", sends, clk.Now())
		}
		// Advance to 1h: Step must return horizon_reached.
		clk.Advance(t0.Add(time.Hour).Sub(clk.Now()))
		if out := m.Step(context.Background(), "sess-1", "coord"); !out.EndedForPark || out.Reason != "horizon_reached" {
			t.Fatalf("expected horizon_reached at 1h, got %+v", out)
		}
	})

	t.Run("enabled spend ceiling with insufficient miss headroom suppresses", func(t *testing.T) {
		clk := newManualClock(t0)
		m := NewManager(clk, Hooks{
			CurrentScope: func(string, string) ScopeFingerprint { return baseScope() },
			SpendSettings: func(string) (SpendSettings, int64) {
				return SpendSettings{EnforceCeiling: true, CeilingNanoUSD: 20_000_000}, 10_000_000
			},
		})
		m.RecordForegroundSuccess(baseCandidate(t0))
		m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L1", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
		clk.Advance(4*time.Minute + 30*time.Second)
		out := m.Step(context.Background(), "sess-1", "coord")
		if !out.Suppressed || !out.EndedForPark || out.Reason != "insufficient_spend_headroom" {
			t.Fatalf("expected insufficient_spend_headroom, got %+v", out)
		}
	})

	t.Run("changed scope, incompatible controls, failed screening, rejection, timeout, miss, restart", func(t *testing.T) {
		clk := newManualClock(t0)
		// 1. Scope changed (policy/credential/model)
		curScope := baseScope()
		m := NewManager(clk, Hooks{CurrentScope: func(string, string) ScopeFingerprint { return curScope }})
		m.RecordForegroundSuccess(baseCandidate(t0))
		m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L1", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
		curScope.Credential = "cred-rotated"
		clk.Advance(4*time.Minute + 30*time.Second)
		if out := m.Step(context.Background(), "sess-1", "coord"); out.Reason != "scope_changed" || !out.EndedForPark {
			t.Fatalf("expected scope_changed, got %+v", out)
		}

		// 2. Incompatible controls on real Anthropic provider (enabled thinking)
		p := anthropic.New("anthropic", "http://127.0.0.1:1", "k", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).
			WithPromptCache(providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheExplicitBreakpoints})
		budget := 2048
		incompatReq := baseCandidate(t0).Request
		incompatReq.ThinkingOverride = &modelcall.ThinkingOverride{BudgetTokens: &budget}
		incompatReq.ThinkingOverrideStyle = modelinfo.ThinkStyleBudgetTokens
		if ok, reason := p.CheckRefreshEligibility(incompatReq); ok || reason != "enabled_thinking_incompatible_with_zero_max_tokens" {
			t.Fatalf("expected enabled thinking incompatible, got ok=%v reason=%q", ok, reason)
		}

		// 3. Screening failure
		mScreen := NewManager(clk, Hooks{
			CurrentScope: func(string, string) ScopeFingerprint { return baseScope() },
			Screen:       func(context.Context, modelcall.CompletionRequest) error { return errors.New("secret detected") },
		})
		mScreen.RecordForegroundSuccess(baseCandidate(clk.Now()))
		mScreen.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L2", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
		clk.Advance(4*time.Minute + 30*time.Second)
		if out := mScreen.Step(context.Background(), "sess-1", "coord"); out.Reason != "screening_failed" || !out.EndedForPark {
			t.Fatalf("expected screening_failed, got %+v", out)
		}

		// 4. Provider miss ends refresh for park and accounts actual miss usage once
		ledger := &fakeLedgerTracker{}
		mMiss := NewManager(clk, Hooks{
			CurrentScope: func(string, string) ScopeFingerprint { return baseScope() },
			Ledger:       ledger,
			Tracker:      ledger,
			Dispatch: func(context.Context, modelcall.CompletionRequest) DispatchResult {
				return DispatchResult{Accepted: true, Usage: modelcall.TokenUsage{Present: true, PromptTokens: 10100, CacheCreationInputTokens: 10000}}
			},
		})
		mMiss.RecordForegroundSuccess(baseCandidate(clk.Now()))
		mMiss.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L3", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
		clk.Advance(4*time.Minute + 30*time.Second)
		if out := mMiss.Step(context.Background(), "sess-1", "coord"); out.Reason != "provider_cache_miss" || !out.EndedForPark || len(ledger.recorded) != 1 {
			t.Fatalf("expected provider_cache_miss ending park with 1 recorded miss, got %+v recorded=%d", out, len(ledger.recorded))
		}

		// 5. Restarted host (fresh Manager) has zero retained prefixes
		restarted := NewManager(clk, Hooks{})
		if restarted.HasActivePark("sess-1", "coord") || restarted.HasHandoff("sess-1", "coord") {
			t.Fatal("restarted host must retain zero prefixes")
		}
	})
}

func TestCacheRefreshInFlightRaceWithForegroundCancelAndNewLease(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clk := newManualClock(t0)
	ledger := &fakeLedgerTracker{}
	inDispatch := make(chan struct{})
	releaseDispatch := make(chan struct{})
	var acceptedCount atomic.Int32

	m := NewManager(clk, Hooks{
		CurrentScope: func(string, string) ScopeFingerprint { return baseScope() },
		Ledger:       ledger,
		Tracker:      ledger,
		TryAdmit:     func(context.Context, string) (func(), bool) { return func() {}, true },
		Dispatch: func(ctx context.Context, req modelcall.CompletionRequest) DispatchResult {
			close(inDispatch)
			<-releaseDispatch
			acceptedCount.Add(1)
			// Even though ctx was canceled by foreground, provider already accepted the call!
			return DispatchResult{
				Accepted: true,
				Usage:    modelcall.TokenUsage{Present: true, PromptTokens: 10100, CacheReadInputTokens: 10000},
			}
		},
	})

	m.RecordForegroundSuccess(baseCandidate(t0))
	m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L-old", Triggers: []WaitTriggerKind{TriggerLocalProcess}})
	clk.Advance(4*time.Minute + 30*time.Second)

	done := make(chan RefreshOutcome, 1)
	go func() {
		done <- m.Step(context.Background(), "sess-1", "coord")
	}()
	<-inDispatch

	// Foreground resumes immediately without joining refresh response, cancels old lease,
	// and later establishes a brand new lease L-new.
	m.CancelForForeground("sess-1", "coord")
	newOrigin := clk.Now().Add(5 * time.Second)
	clk.Advance(5 * time.Second)
	m.RecordForegroundSuccess(baseCandidate(newOrigin))
	if !m.TransferToPark(Lease{SessionID: "sess-1", AgentID: "coord", LeaseID: "L-new", Triggers: []WaitTriggerKind{TriggerLocalProcess}}) {
		t.Fatal("expected L-new to park cleanly")
	}

	// Now let the old canceled in-flight response complete.
	close(releaseDispatch)
	<-done

	// 1. Accepted call was accounted exactly once.
	if acceptedCount.Load() != 1 || len(ledger.recorded) != 1 {
		t.Fatalf("expected accepted call accounted once, accepted=%d recorded=%d", acceptedCount.Load(), len(ledger.recorded))
	}
	// 2. Old canceled response MUST NOT overwrite or settle L-new!
	if !m.HasActivePark("sess-1", "coord") {
		t.Fatal("old canceled response settled or cleared L-new")
	}
	due, _, ok := m.NextDeadline("sess-1", "coord")
	wantDue := newOrigin.Add(5*time.Minute - DefaultRefreshLeadTime)
	if !ok || !due.Equal(wantDue) {
		t.Fatalf("L-new deadline = %v (ok=%v), want %v (old response must not mutate L-new)", due, ok, wantDue)
	}
}
