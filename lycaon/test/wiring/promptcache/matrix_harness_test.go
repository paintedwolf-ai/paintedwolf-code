package promptcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

type failClosedLoopbackServer struct {
	server    *httptest.Server
	mu        sync.Mutex
	attempts  []ObservedWireAttempt
	failStep  int
	failed    bool
	sim       *promptcachesim.Simulator
	clock     *promptcachesim.ManualClock
	callSeq   atomic.Int64
	routeKind string
}

func newFailClosedLoopbackServer(t *testing.T, routeKind string, sim *promptcachesim.Simulator, clk *promptcachesim.ManualClock, failOnceAtStep int) *failClosedLoopbackServer {
	t.Helper()
	f := &failClosedLoopbackServer{
		failStep:  failOnceAtStep,
		sim:       sim,
		clock:     clk,
		routeKind: routeKind,
	}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body failed", http.StatusInternalServerError)
			return
		}
		if r.URL.Path != "/messages" && r.URL.Path != "/chat/completions" {
			http.Error(w, "fail-closed: unexpected route "+r.URL.Path, http.StatusForbidden)
			return
		}
		sum := sha256.Sum256(body)
		digest := hex.EncodeToString(sum[:8])
		seq := int(f.callSeq.Add(1))

		f.mu.Lock()
		shouldFail := f.failStep > 0 && seq == f.failStep && !f.failed
		if shouldFail {
			f.failed = true
		}
		f.attempts = append(f.attempts, ObservedWireAttempt{
			TransportID:  fmt.Sprintf("%s-conn-%d", f.routeKind, seq),
			Route:        r.URL.Path,
			ProducerKind: modelcall.ProducerCoordinator,
			StepIndex:    seq,
			BodyDigest:   digest,
			InputTokens:  max(100, len(body)/4),
			StatusCode:   http.StatusOK,
		})
		f.mu.Unlock()

		if shouldFail {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"injected_429"}}`))
			return
		}

		res, err := f.sim.Send(promptcachesim.WireRequest{
			Body:      body,
			SessionID: "pc03-sess",
			AgentID:   "coord",
		})
		if err != nil {
			http.Error(w, "sim error: "+err.Error(), http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/messages" {
			resp := map[string]any{
				"id":          fmt.Sprintf("msg_%d", seq),
				"type":        "message",
				"role":        "assistant",
				"content":     []map[string]any{{"type": "text", "text": "ok"}},
				"stop_reason": "end_turn",
				"usage": map[string]any{
					"input_tokens":                res.Usage.UncachedInputTokens,
					"output_tokens":               16,
					"cache_read_input_tokens":     res.Usage.CacheReadTokens,
					"cache_creation_input_tokens": res.Usage.CacheWriteTotalTokens,
					"cache_creation": map[string]any{
						"ephemeral_1h_input_tokens": res.Usage.CacheWrite1HTokens,
					},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		resp := map[string]any{
			"id": fmt.Sprintf("chatcmpl_%d", seq),
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "ok"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{
				"prompt_tokens":     res.Usage.TotalInputTokens,
				"completion_tokens": 16,
				"prompt_tokens_details": map[string]any{
					"cached_tokens": res.Usage.CacheReadTokens,
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(f.server.Close)
	return f
}

func TestPC03LoopbackMatrixDispatchAndSimulatorReconciliation(t *testing.T) {
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "load config", err)
	matrix, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "build matrix", err)
	if len(matrix) != 24 {
		t.Fatalf("matrix cells = %d, want 24", len(matrix))
	}

	t.Run("real Anthropic and OpenAI-compat dispatches through fail-closed loopback into promptcachesim", func(t *testing.T) {
		clk := promptcachesim.NewManualClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
		counter := promptcachesim.NewFixtureCounter(func(s string) int { return max(1, len(s)/4) })

		// 1. Direct Claude Messages route (explicit 1h standing + 5m history checkpoints)
		claudePolicy := providerprofile.PromptCachePolicy{
			Mode: providerprofile.PromptCacheExplicitBreakpoints,
			Lifetime: providerprofile.PromptCacheLifetime{
				Standing: providerprofile.CacheDuration(time.Hour),
				History:  providerprofile.CacheDuration(5 * time.Minute),
			},
		}
		claudeProf := promptcachesim.ResolveProfile(promptcachesim.DialectAnthropic, claudePolicy, "claude-sonnet-4-6")
		claudeSim := promptcachesim.NewSimulator(claudeProf, clk, counter)
		claudeLoop := newFailClosedLoopbackServer(t, "direct_claude", claudeSim, clk, 0)

		ap := anthropic.New("anthropic", claudeLoop.server.URL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).
			WithPromptCache(claudePolicy)

		standingText := strings.Repeat("standing policy rule block ", 220) // >1024 tokens
		history1 := strings.Repeat("history turn one payload ", 200)
		history2 := strings.Repeat("history turn two appended payload ", 80)

		ledger := providerwire.NewPromptCacheLedger()
		scope := providerwire.PromptCacheScope("anthropic", "claude-sonnet-4-6", modelcall.RequestDebug{SessionID: "pc03-sess", AgentType: "coord", Purpose: "turn"})

		// Turn 1 (cold write)
		req1 := modelcall.CompletionRequest{
			Model: "claude-sonnet-4-6",
			Debug: modelcall.RequestDebug{SessionID: "pc03-sess", AgentType: "coord", Purpose: "turn"},
			Messages: []api.Message{
				{Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
				{Role: api.MessageRoleUser, Content: history1, PromptCacheBreakpoint: api.PromptCacheTierHistory},
			},
			ControlCapture: &modelcall.RequestControlCapture{},
		}
		req1.Provenance = modelcall.BuildPromptProvenance(req1.Messages, nil, "pc03-sess", "coord", "r1")
		c1, err := ap.Complete(context.Background(), req1)
		testutil.FailErr(t, "claude turn 1", err)
		obs1 := ledger.Observe(scope, req1, claudePolicy, c1.Usage, clk.Now(), clk.Now().Add(time.Second), false)
		testutil.FailErr(t, "validate ledger turn 1", providerwire.ValidateBreakLedger(obs1))
		if c1.Usage.CacheCreationInputTokens == 0 {
			t.Fatalf("expected cold cache creation on turn 1, got usage %+v", c1.Usage)
		}

		// Turn 2 (pure append -> warm read of standing + history1)
		clk.Advance(10 * time.Second)
		req2 := modelcall.CompletionRequest{
			Model: "claude-sonnet-4-6",
			Debug: modelcall.RequestDebug{SessionID: "pc03-sess", AgentType: "coord", Purpose: "turn"},
			Messages: []api.Message{
				{Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
				{Role: api.MessageRoleUser, Content: history1},
				{Role: api.MessageRoleAssistant, Content: "ok"},
				{Role: api.MessageRoleUser, Content: history2, PromptCacheBreakpoint: api.PromptCacheTierHistory},
			},
			ControlCapture: &modelcall.RequestControlCapture{},
		}
		req2.Provenance = modelcall.BuildPromptProvenance(req2.Messages, nil, "pc03-sess", "coord", "r2")
		c2, err := ap.Complete(context.Background(), req2)
		testutil.FailErr(t, "claude turn 2", err)
		obs2 := ledger.Observe(scope, req2, claudePolicy, c2.Usage, clk.Now(), clk.Now().Add(time.Second), false)
		testutil.FailErr(t, "validate ledger turn 2", providerwire.ValidateBreakLedger(obs2))
		if c2.Usage.CacheReadInputTokens == 0 {
			t.Fatalf("expected warm cache read on turn 2 append, got usage %+v", c2.Usage)
		}

		// 2. Automatic-prefix OpenAI-compat route
		oaiPolicy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
		oaiProf := promptcachesim.ResolveProfile(promptcachesim.DialectOpenAI, oaiPolicy, "gpt-5.4")
		oaiSim := promptcachesim.NewSimulator(oaiProf, clk, counter)
		oaiLoop := newFailClosedLoopbackServer(t, "automatic_prefix", oaiSim, clk, 0)

		op := openaicompat.New("openai", oaiLoop.server.URL, "fixture-key", []modelinfo.Entry{{ID: "gpt-5.4"}}).
			WithPromptCache(oaiPolicy)
		oReq1 := modelcall.CompletionRequest{
			Model: "gpt-5.4",
			Debug: modelcall.RequestDebug{SessionID: "pc03-sess", AgentType: "coord", Purpose: "turn"},
			Messages: []api.Message{
				{Role: api.MessageRoleSystem, Content: standingText},
				{Role: api.MessageRoleUser, Content: history1},
			},
			ControlCapture: &modelcall.RequestControlCapture{},
		}
		_, err = op.Complete(context.Background(), oReq1)
		testutil.FailErr(t, "openai turn 1", err)
		oReq2 := oReq1
		oReq2.Messages = append(append([]api.Message(nil), oReq1.Messages...),
			api.Message{Role: api.MessageRoleAssistant, Content: "ok"},
			api.Message{Role: api.MessageRoleUser, Content: history2},
		)
		oComp2, err := op.Complete(context.Background(), oReq2)
		testutil.FailErr(t, "openai turn 2", err)
		if oComp2.Usage.CacheReadInputTokens == 0 {
			t.Fatalf("expected automatic-prefix cache read on turn 2, got usage %+v", oComp2.Usage)
		}
	})

	t.Run("fail-closed isolation rejects unexpected route paths", func(t *testing.T) {
		clk := promptcachesim.NewManualClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
		counter := promptcachesim.NewFixtureCounter(func(s string) int { return max(1, len(s)/4) })
		sim := promptcachesim.NewSimulator(promptcachesim.ResolveProfile(promptcachesim.DialectAnthropic, providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheExplicitBreakpoints}, "claude-sonnet-4-6"), clk, counter)
		loop := newFailClosedLoopbackServer(t, "isolation", sim, clk, 0)

		resp, err := http.Post(loop.server.URL+"/unexpected/external", "application/json", strings.NewReader(`{}`))
		testutil.FailErr(t, "post unexpected", err)
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("unexpected route must fail closed with 403, got %d", resp.StatusCode)
		}
	})
}
