package cacherefresh

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

type loopbackRefreshStats struct {
	refreshSeen      atomic.Int32
	refreshMaxTokens int
	refreshHasTail   bool
}

func newLoopbackAnthropicSimServer(
	sim *promptcachesim.Simulator,
	prof promptcachesim.ResolvedProfile,
	counter promptcachesim.UnitCounter,
) (*httptest.Server, *loopbackRefreshStats) {
	stats := &loopbackRefreshStats{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read error", http.StatusInternalServerError)
			return
		}
		var raw struct {
			MaxTokens int  `json:"max_tokens"`
			Stream    bool `json:"stream"`
		}
		_ = json.Unmarshal(body, &raw)
		isRefresh := raw.MaxTokens == 0
		if isRefresh {
			stats.refreshSeen.Add(1)
			stats.refreshMaxTokens = raw.MaxTokens
			stats.refreshHasTail = strings.Contains(string(body), "VOLATILE_TAIL_MARKER")
		}
		parsed, err := promptcachesim.ParseAnthropicRequest(body, prof, counter, promptcachesim.ParseOptions{})
		if err != nil {
			http.Error(w, "parse error: "+err.Error(), http.StatusBadRequest)
			return
		}
		res, err := sim.Simulate(promptcachesim.SimRequest{
			Namespace: promptcachesim.Namespace{
				RouteID: "anthropic",
				Model:   "claude-sonnet-4-6",
			},
			Profile:   prof,
			Counter:   counter,
			Parsed:    parsed,
			IsRefresh: isRefresh,
		})
		if err != nil {
			http.Error(w, "sim error: "+err.Error(), http.StatusBadRequest)
			return
		}
		content := []map[string]any{{"type": "text", "text": "assistant reply"}}
		outToks := 12
		if isRefresh {
			content = nil
			outToks = 0
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          "msg_loopback",
			"type":        "message",
			"role":        "assistant",
			"content":     content,
			"stop_reason": "end_turn",
			"usage": map[string]any{
				"input_tokens":                res.Bins.Uncached,
				"output_tokens":               outToks,
				"cache_read_input_tokens":     res.Bins.Read,
				"cache_creation_input_tokens": res.Bins.TotalWrites(),
				"cache_creation": map[string]any{
					"ephemeral_1h_input_tokens": res.Bins.WriteByTTL[time.Hour],
				},
			},
		})
	}))
	return srv, stats
}

func TestCacheRefreshHostToLoopbackWarmResumeProof(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	counter := promptcachesim.NewFixtureCounter("pc12-fixture", func(s string) int { return max(1, len(s)/4) })

	policy := providerprofile.PromptCachePolicy{
		Mode: providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	prof := promptcachesim.ResolveProfile(policy, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	sim := promptcachesim.NewSimulator(clk)

	srv, stats := newLoopbackAnthropicSimServer(sim, prof, counter)
	defer srv.Close()

	ap := anthropic.New("anthropic", srv.URL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).
		WithPromptCache(policy)
	t.Cleanup(ap.CloseIdleConnections)

	standingText := strings.Repeat("standing policy block ", 450) // >2048 tokens (Sonnet 4.6 min eligible)
	historyText := strings.Repeat("history checkpoint block ", 240)
	tailText := "VOLATILE_TAIL_MARKER turn_state"

	thinkOff := false
	// 1. Foreground Turn 1 writes 1h standing + 5m history checkpoints to simulator.
	fgReq1 := modelcall.CompletionRequest{
		Model:            "claude-sonnet-4-6",
		ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
		Debug:            modelcall.RequestDebug{SessionID: "sess-loopback", AgentType: "coord", Purpose: "turn"},
		Messages: []api.Message{
			{Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{Role: api.MessageRoleUser, Content: historyText, PromptCacheBreakpoint: api.PromptCacheTierHistory},
			{Role: api.MessageRoleSystem, Content: tailText},
		},
		ControlCapture: &modelcall.RequestControlCapture{},
	}
	fgComp1, err := ap.Complete(context.Background(), fgReq1)
	if err != nil {
		t.Fatalf("foreground turn 1: %v", err)
	}
	if fgComp1.Usage.CacheCreationInputTokens == 0 || fgComp1.Usage.CacheCreation1HInputTokens == 0 {
		t.Fatalf("expected 1h + 5m cache creation on turn 1, got %+v", fgComp1.Usage)
	}

	// 2. Hand off to cacherefresh.Manager and park on eligible local process lease.
	ledger := &fakeLedgerTracker{}
	var lastDispatchErr error
	hooks := completeHooks(ledger, func(ctx context.Context, req modelcall.CompletionRequest) DispatchResult {
		comp, err := ap.Complete(ctx, req)
		if err != nil {
			lastDispatchErr = err
			return DispatchResult{Accepted: true, Err: err}
		}
		return DispatchResult{Accepted: true, Usage: comp.Usage}
	})
	hooks.CheckEligibility = ap.CheckRefreshEligibility
	mgr := NewManager(clk, hooks)
	standingToks := fgComp1.Usage.CacheCreation1HInputTokens
	histDeltaToks := fgComp1.Usage.CacheCreationInputTokens - standingToks
	if !mgr.RecordForegroundSuccess(CandidatePrefix{
		SessionID:                "sess-loopback",
		AgentID:                  "coord",
		OriginStartedAt:          t0,
		HistoryTTL:               5 * time.Minute,
		StandingCheckpointTokens: standingToks,
		HistoryDeltaTokens:       histDeltaToks,
		FramingUncachedTokens:    32,
		Request:                  fgReq1,
		Scope:                    baseScope(),
		OriginUsage:              fgComp1.Usage,
		Rates:                    baseRates(),
	}) {
		t.Fatal("expected foreground handoff accepted")
	}
	if !mgr.TransferToPark(Lease{SessionID: "sess-loopback", AgentID: "coord", LeaseID: "lease-1", Triggers: []WaitTriggerKind{TriggerLocalProcess}}) {
		t.Fatal("expected park transfer")
	}

	// 3. Drive refresh through StartScheduler + tickCh (WITHOUT calling Step from the test!).
	schedCtx, schedCancel := context.WithCancel(context.Background())
	tickCh := make(chan time.Time, 1)
	schedDone := mgr.StartScheduler(schedCtx, tickCh)
	clk.Advance(4*time.Minute + 30*time.Second)
	tickCh <- clk.Now()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ledger.mu.Lock()
		n := len(ledger.recorded)
		ledger.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	schedCancel()
	<-schedDone
	if stats.refreshSeen.Load() != 1 || stats.refreshMaxTokens != 0 || stats.refreshHasTail {
		t.Fatalf("unexpected scheduled loopback refresh wire: seen=%d max_tokens=%d hasTail=%v", stats.refreshSeen.Load(), stats.refreshMaxTokens, stats.refreshHasTail)
	}
	if len(ledger.recorded) != 1 || ledger.recorded[0].CompletionTokens != 0 {
		t.Fatalf("expected 1 zero-output refresh cost receipt, got recorded=%+v unknown=%+v voided=%+v dispatchErr=%v",
			ledger.recorded, ledger.unknown, ledger.voided, lastDispatchErr)
	}

	// 4. Advance to 6m00s (past original 5m TTL!) and dispatch foreground Turn 2:
	// MUST get a warm cache read covering both standing and history1!
	clk.Advance(1*time.Minute + 30*time.Second)
	mgr.CancelForForeground("sess-loopback", "coord")

	fgReq2 := modelcall.CompletionRequest{
		Model:            "claude-sonnet-4-6",
		ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
		Debug:            modelcall.RequestDebug{SessionID: "sess-loopback", AgentType: "coord", Purpose: "turn"},
		Messages: []api.Message{
			{Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{Role: api.MessageRoleUser, Content: historyText},
			{Role: api.MessageRoleAssistant, Content: fgComp1.Content},
			{Role: api.MessageRoleUser, Content: "next user step after park", PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
		ControlCapture: &modelcall.RequestControlCapture{},
	}
	fgComp2, err := ap.Complete(context.Background(), fgReq2)
	if err != nil {
		t.Fatalf("foreground turn 2: %v", err)
	}
	if fgComp2.Usage.CacheReadInputTokens < standingToks+histDeltaToks {
		t.Fatalf("expected warm foreground resume read >= %d after refresh, got %+v", standingToks+histDeltaToks, fgComp2.Usage)
	}
}
