package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/pricing"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

type hostRefreshLedgerTracker struct {
	mu       sync.Mutex
	begun    []cost.UsageEvent
	recorded []cost.UsageEvent
	unknown  []string
	voided   []string
	recCh    chan cost.UsageEvent
}

func (f *hostRefreshLedgerTracker) BeginCall(_ context.Context, ev cost.UsageEvent) error {
	f.mu.Lock()
	f.begun = append(f.begun, ev)
	f.mu.Unlock()
	return nil
}

func (f *hostRefreshLedgerTracker) MarkCallUnknown(_ context.Context, callID string) error {
	f.mu.Lock()
	f.unknown = append(f.unknown, callID)
	f.mu.Unlock()
	return nil
}

func (f *hostRefreshLedgerTracker) VoidCall(_ context.Context, callID string) error {
	f.mu.Lock()
	f.voided = append(f.voided, callID)
	f.mu.Unlock()
	return nil
}

func (f *hostRefreshLedgerTracker) RecordUsage(_ context.Context, ev cost.UsageEvent) error {
	f.mu.Lock()
	f.recorded = append(f.recorded, ev)
	f.mu.Unlock()
	if f.recCh != nil {
		select {
		case f.recCh <- ev:
		default:
		}
	}
	return nil
}

func (f *hostRefreshLedgerTracker) Estimate(_ context.Context, _, _ string, usage cost.TokenUsage) (cost.CostEstimate, error) {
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

func (f *hostRefreshLedgerTracker) Summary(context.Context, api.CostScope, string, string) (api.CostSummary, error) {
	return api.CostSummary{}, nil
}

func (f *hostRefreshLedgerTracker) ProjectReport(context.Context, string, cost.ReportQuery) (api.ProjectCostReport, error) {
	return api.ProjectCostReport{}, nil
}

func (f *hostRefreshLedgerTracker) ClaimSpendWarning(context.Context, string, float64) (bool, error) {
	return false, nil
}

func (f *hostRefreshLedgerTracker) ClearSpendWarning(context.Context, string) error { return nil }

func testAnthropicDualTTLPolicy() providerprofile.PromptCachePolicy {
	return providerprofile.PromptCachePolicy{
		Mode: providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
}

func testRefreshRates() cacherefresh.RateSpec {
	return cacherefresh.RateSpec{
		Known:                    true,
		BaseInputNanoPerToken:    3000,
		CacheReadNanoPerToken:    300,
		CacheWrite5MNanoPerToken: 3750,
		CacheWrite1HNanoPerToken: 6000,
	}
}

func newHostComposedAnthropicSimServer(
	sim *promptcachesim.Simulator,
	prof promptcachesim.ResolvedProfile,
	counter promptcachesim.UnitCounter,
) (*httptest.Server, *sync.Mutex, *[][]byte) {
	var mu sync.Mutex
	var capturedBodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedBodies = append(capturedBodies, body)
		mu.Unlock()
		var raw struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.Unmarshal(body, &raw)
		isRefresh := raw.MaxTokens == 0
		parsed, err := promptcachesim.ParseAnthropicRequest(body, prof, counter, promptcachesim.ParseOptions{})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		res, err := sim.Simulate(promptcachesim.SimRequest{
			Profile:   prof,
			Namespace: promptcachesim.Namespace{RouteID: "anthropic-host", Model: "claude-sonnet-4-6"},
			Counter:   counter,
			Parsed:    parsed,
			IsRefresh: isRefresh,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		write1H := res.Bins.WriteByTTL[time.Hour]
		writeTotal := res.Bins.TotalWrites()
		content := []map[string]any{{"type": "text", "text": "ok"}}
		if isRefresh {
			content = nil
		}
		resp := map[string]any{
			"id":          "msg_host_refresh",
			"type":        "message",
			"role":        "assistant",
			"model":       "claude-sonnet-4-6",
			"content":     content,
			"stop_reason": "end_turn",
			"usage": map[string]any{
				"input_tokens":                res.Bins.Uncached,
				"output_tokens":               0,
				"cache_read_input_tokens":     res.Bins.Read,
				"cache_creation_input_tokens": writeTotal,
				"cache_creation": map[string]any{
					"ephemeral_1h_input_tokens": write1H,
					"ephemeral_5m_input_tokens": writeTotal - write1H,
				},
			},
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	return srv, &mu, &capturedBodies
}

func TestServiceCacheRefreshHostComposedScheduledFlow(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	policy := testAnthropicDualTTLPolicy()
	prof := promptcachesim.ResolveProfile(policy, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	counter := promptcachesim.NewFixtureCounter("pc12-host", func(s string) int { return max(1, len(s)/4) })

	srv, mu, capturedBodies := newHostComposedAnthropicSimServer(sim, prof, counter)
	defer srv.Close()

	rawProvider := anthropic.New("anthropic-host", srv.URL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).
		WithPromptCache(policy)
	t.Cleanup(rawProvider.CloseIdleConnections)

	tracker := &hostRefreshLedgerTracker{recCh: make(chan cost.UsageEvent, 4)}
	tickCh := make(chan time.Time, 4)
	scope := cacherefresh.ScopeFingerprint{
		ProviderID:     "anthropic-host",
		Model:          "claude-sonnet-4-6",
		CacheNamespace: "anthropic-host|claude-sonnet-4-6|explicit_breakpoints",
		Route:          "anthropic-host",
	}
	rates := testRefreshRates()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc := &Service{
		Capacity: NewCapacityGate(CapacityPolicy{}),
		Refusals: providerretry.NewModelRefusalGate(),
	}
	svc.AttachCacheRefresh(ctx, CacheRefreshWiringConfig{
		Clock:           clk,
		TickCh:          tickCh,
		MaxRequestBytes: 2 * 1024 * 1024,
		HandoffTTL:      30 * time.Second,
		Horizon:         15 * time.Minute,
		LeadTime:        30 * time.Second,
		Ledger:          tracker,
		Tracker:         tracker,
		SpendSettings:   func(string) (cacherefresh.SpendSettings, int64) { return cacherefresh.SpendSettings{}, 0 },
		ReserveHeadroom: func(string, int64) (func(), bool) { return func() {}, true },
		CurrentScope:    func(string, string) cacherefresh.ScopeFingerprint { return scope },
		RatesFor:        func(string, string) cacherefresh.RateSpec { return rates },
		ProviderLookup:  func(string) (modelcall.Provider, error) { return rawProvider, nil },
		Screen:          func(context.Context, modelcall.CompletionRequest) error { return nil },
	})
	defer func() { _ = svc.Close(context.Background()) }()

	fg := svc.WrapForegroundProvider(rawProvider)
	thinkOff := false
	standingText := strings.Repeat("standing policy section for host composed refresh test. ", 260)
	historyText := strings.Repeat("fitted history turn context for warm resume verification. ", 220)

	toolArgs := map[string]any{"path": "original.go"}
	schemaProps := map[string]any{"path": map[string]any{"type": "string"}}
	visBytes := []byte("original-png")
	req1 := modelcall.CompletionRequest{
		Model:            "claude-sonnet-4-6",
		ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
		Debug:            modelcall.RequestDebug{SessionID: "sess-host-1", AgentType: "coordinator", Purpose: "turn"},
		Tools:            []tools.ToolMeta{{Name: "read", Description: "read", ArgsSchema: map[string]any{"type": "object", "properties": schemaProps}}},
		Messages: []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "u1", Role: api.MessageRoleUser, Content: "read original.go"},
			{ID: "a1", Role: api.MessageRoleAssistant, Content: "calling read", ToolCalls: []api.ToolCall{{ID: "tc1", Name: "read", Args: toolArgs}}},
			{ID: "t1", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
				Tool: "read", ToolCallID: "tc1", Content: historyText,
				Visual: &api.VisualArtifact{ID: "v1", Mime: "image/png", Bytes: visBytes, Perceive: true},
			}, PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
	}

	// 1. Ordinary foreground send captures immutable prefix automatically.
	c1, err := fg.Complete(ctx, req1)
	testutil.FailErr(t, "foreground turn 1", err)
	if c1.Usage.CacheCreationInputTokens == 0 {
		t.Fatalf("expected cache write on turn 1, got %+v", c1.Usage)
	}

	// Mutate caller-owned nested Args, ArgsSchema, and Visual bytes immediately!
	toolArgs["path"] = "MUTATED.go"
	schemaProps["path"] = map[string]any{"type": "integer"}
	visBytes[0] = 'X'

	// 2. Enter eligible typed park and trigger due refresh purely via background scheduler tick (NO Step call!).
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: "sess-host-1",
		AgentID:   "coordinator",
		LeaseID:   "lease-host-1",
		Triggers:  []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected TransferToPark to arm eligible typed wait")
	}

	clk.Advance(4*time.Minute + 40*time.Second)
	tickCh <- clk.Now()

	select {
	case ev := <-tracker.recCh:
		if ev.Caller != cost.CallerCacheRefresh {
			t.Fatalf("expected refresh caller accounting, got %q", ev.Caller)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for background scheduler refresh dispatch")
	}

	// Verify exactly one refresh usage record (no double-recording) and zero mutation leakage!
	tracker.mu.Lock()
	recCount := len(tracker.recorded)
	tracker.mu.Unlock()
	if recCount != 1 {
		t.Fatalf("expected exactly 1 refresh RecordUsage event (no double-recording), got %d", recCount)
	}
	mu.Lock()
	if len(*capturedBodies) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 wire requests (turn 1 + scheduled refresh), got %d", len(*capturedBodies))
	}
	refreshWire := string((*capturedBodies)[1])
	mu.Unlock()
	if strings.Contains(refreshWire, "MUTATED.go") {
		t.Fatal("caller mutation leaked into captured refresh snapshot")
	}
	if !strings.Contains(refreshWire, `"max_tokens":0`) {
		t.Fatalf("scheduled refresh must send max_tokens=0, got %s", refreshWire[:min(200, len(refreshWire))])
	}

	// 3. Advance clock another 3m (total 7m40s > 5m original TTL!) and resume via ordinary foreground Complete.
	clk.Advance(3 * time.Minute)
	req2 := req1
	req2.Messages = []api.Message{
		{ID: "sys", Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
		{ID: "u1", Role: api.MessageRoleUser, Content: "read original.go"},
		{ID: "a1", Role: api.MessageRoleAssistant, Content: "calling read", ToolCalls: []api.ToolCall{{ID: "tc1", Name: "read", Args: map[string]any{"path": "original.go"}}}},
		{ID: "t1", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
			Tool: "read", ToolCallID: "tc1", Content: historyText,
			Visual: &api.VisualArtifact{ID: "v1", Mime: "image/png", Bytes: []byte("original-png"), Perceive: true},
		}},
		{ID: "u2", Role: api.MessageRoleUser, Content: "resumed after wait", PromptCacheBreakpoint: api.PromptCacheTierHistory},
	}
	req2.Tools = []tools.ToolMeta{{Name: "read", Description: "read", ArgsSchema: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}}}
	c2, err := fg.Complete(ctx, req2)
	testutil.FailErr(t, "foreground warm resume", err)
	if c2.Usage.CacheReadInputTokens == 0 {
		t.Fatalf("expected warm 5m history cache READ after scheduled refresh, got %+v", c2.Usage)
	}
}
