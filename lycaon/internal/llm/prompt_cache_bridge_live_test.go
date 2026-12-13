package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

func TestPC07LiveUnseededSecondSendAndSimulatorReadWriteBins(t *testing.T) {
	providerwire.ClearCommittedHistoryBoundaries()
	t.Cleanup(providerwire.ClearCommittedHistoryBoundaries)

	var mu sync.Mutex
	var bodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, raw)
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"msg_pc07",
			"type":"message",
			"role":"assistant",
			"model":"claude-sonnet-4-6",
			"content":[{"type":"text","text":"ok"}],
			"stop_reason":"end_turn",
			"usage":{"input_tokens":7200,"output_tokens":12,"cache_creation_input_tokens":7000,"cache_read_input_tokens":0}
		}`))
	}))
	defer srv.Close()

	p := anthropic.New("anthropic-live", srv.URL, "fixture-key", "claude-sonnet-4-6", providerprofile.Anthropic())
	t.Cleanup(p.CloseIdleConnections)

	thinkOff := false
	standingText := strings.Repeat("standing policy section for prompt cache minimum threshold. ", 260)
	historyText := strings.Repeat("initial fitted history context for bridge lookup verification. ", 120)

	// Turn 1: real Complete through captureLLMComplete WITHOUT manual RecordCommittedHistoryBoundary
	// and WITHOUT prepopulating test-only Provenance.CacheNamespace.
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	providerwire.SetPriorBoundaryClock(func() time.Time { return now })
	t.Cleanup(func() { providerwire.SetPriorBoundaryClock(nil) })

	req1 := modelcall.CompletionRequest{
		Model:            "claude-sonnet-4-6",
		ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
		ControlCapture:   &modelcall.RequestControlCapture{},
		Debug:            modelcall.RequestDebug{SessionID: "sess-live-bridge", AgentType: "worker", Purpose: "turn"},
		Messages: []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "h-1", Role: api.MessageRoleUser, Content: historyText, PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
	}
	if _, err := captureLLMComplete("anthropic-live", providerprofile.Anthropic(), req1, func() (*modelcall.Completion, error) {
		return p.Complete(context.Background(), req1)
	}); err != nil {
		t.Fatalf("turn 1 Complete: %v", err)
	}

	// Turn 2: append 24 alternating user/assistant turns so h-1 is outside Claude's 20-block lookback.
	// Do NOT manually seed RecordCommittedHistoryBoundary; captureLLMComplete from Turn 1 must have bound it.
	msgs2 := []api.Message{
		{ID: "sys", Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
		{ID: "h-1", Role: api.MessageRoleUser, Content: historyText},
	}
	for i := range 24 {
		role := api.MessageRoleAssistant
		if i%2 == 1 {
			role = api.MessageRoleUser
		}
		msgs2 = append(msgs2, api.Message{
			ID:      fmt.Sprintf("step-%d", i),
			Role:    role,
			Content: fmt.Sprintf("alternating step %d payload", i),
		})
	}
	msgs2[len(msgs2)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
	req2 := req1
	req2.Messages = msgs2
	req2.ControlCapture = &modelcall.RequestControlCapture{}
	if _, err := captureLLMComplete("anthropic-live", providerprofile.Anthropic(), req2, func() (*modelcall.Completion, error) {
		return p.Complete(context.Background(), req2)
	}); err != nil {
		t.Fatalf("turn 2 Complete: %v", err)
	}

	// Verify production peer-worker isolation (same AgentType "worker", distinct SessionID)
	// and unseeded TTL expiry transition using the injected clock!
	peerReq := req2
	peerReq.Debug.SessionID = "sess-live-peer-worker-2"
	if peerProj := providerwire.ProjectPromptCacheForRoute("anthropic-live", peerReq, providerprofile.Anthropic().PromptCache, modelinfo.ModelCapabilities{}); peerProj.BridgeIndex != -1 {
		t.Fatalf("peer worker with distinct SessionID must not inherit boundary: %+v", peerProj)
	}
	// Verify credential rotation on the SAME providerID/model/profile isolates the boundary!
	pRotated := anthropic.New("anthropic-live", srv.URL, "rotated-fixture-key", "claude-sonnet-4-6", providerprofile.Anthropic())
	t.Cleanup(pRotated.CloseIdleConnections)
	reqRotated := req2
	reqRotated.ControlCapture = &modelcall.RequestControlCapture{}
	wireRotated := pRotated.Prepare(reqRotated, false)
	rawRotated, err := json.Marshal(wireRotated)
	if err != nil {
		t.Fatalf("marshal wireRotated: %v", err)
	}
	parsedRotated, err := promptcachesim.ParseAnthropicRequest(rawRotated, promptcachesim.ResolveProfile(providerprofile.Anthropic().PromptCache, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6"), promptcachesim.NewFixtureCounter("rot", func(s string) int { return max(1, len(s)/4) }), promptcachesim.ParseOptions{})
	if err != nil {
		t.Fatalf("parse wireRotated: %v", err)
	}
	if len(parsedRotated.Markers) != 2 {
		t.Fatalf("credential rotation on same providerID/model must not reuse prior bridge (want 2 markers, got %d)", len(parsedRotated.Markers))
	}

	// Advance clock past 5m history TTL -> unseeded boundary must expire cleanly!
	now = now.Add(6 * time.Minute)
	if expProj := providerwire.ProjectPromptCacheForRoute("anthropic-live", req2, providerprofile.Anthropic().PromptCache, modelinfo.ModelCapabilities{}); expProj.BridgeIndex != -1 {
		t.Fatalf("boundary past 5m TTL must expire via injected clock, got %+v", expProj)
	}
	// Restore clock to active window for remaining subtests.
	now = time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)

	mu.Lock()
	if len(bodies) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 captured wire requests, got %d", len(bodies))
	}
	body1, body2 := bodies[0], bodies[1]
	mu.Unlock()

	// Verify Turn 2's wire payload contains an explicit bridge cache_control on h-1 (index 0 in Anthropic messages)
	// AND on the new history boundary, with NO top-level cache_control!
	var wire2 map[string]any
	if err := json.Unmarshal(body2, &wire2); err != nil {
		t.Fatalf("unmarshal wire2: %v", err)
	}
	if _, hasTop := wire2["cache_control"]; hasTop {
		t.Fatalf("Decision 001 violation: top-level cache_control emitted on Turn 2")
	}

	// Simulate Turn 1 -> Turn 2 with promptcachesim to prove the live-emitted bridge converts a miss into a cache READ!
	clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))
	sim := promptcachesim.NewSimulator(clk)
	prof := promptcachesim.ResolveProfile(providerprofile.Anthropic().PromptCache, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	counter := promptcachesim.NewFixtureCounter("pc07-live", func(s string) int { return max(1, len(s)/4) })

	parsed1, err := promptcachesim.ParseAnthropicRequest(body1, prof, counter, promptcachesim.ParseOptions{})
	if err != nil {
		t.Fatalf("parse body1: %v", err)
	}
	res1 := sim.Simulate(promptcachesim.SimRequest{
		Profile:   prof,
		Namespace: promptcachesim.Namespace{RouteID: "anthropic-live", Model: "claude-sonnet-4-6"},
		Parsed:    parsed1,
	})
	if res1.Billing.TotalWrites() == 0 {
		t.Fatalf("turn 1 expected cache write, got %+v", res1.Billing)
	}

	clk.Advance(10 * time.Second)
	parsed2, err := promptcachesim.ParseAnthropicRequest(body2, prof, counter, promptcachesim.ParseOptions{})
	if err != nil {
		t.Fatalf("parse body2: %v", err)
	}
	if len(parsed2.Markers) < 3 {
		t.Fatalf("turn 2 expected standing + bridge + current history markers (>=3), got %d", len(parsed2.Markers))
	}
	res2 := sim.Simulate(promptcachesim.SimRequest{
		Profile:   prof,
		Namespace: promptcachesim.Namespace{RouteID: "anthropic-live", Model: "claude-sonnet-4-6"},
		Parsed:    parsed2,
	})
	if res2.Billing.Read < res1.Billing.TotalWrites() {
		t.Fatalf("expected live bridge to read full Turn 1 prefix (%d tokens), got read=%d billing=%+v", res1.Billing.TotalWrites(), res2.Billing.Read, res2.Billing)
	}

	// Now verify 30 parallel tool calls collapse inside Claude's 20-block lookback and HIT WITHOUT needing a bridge!
	t.Run("30 parallel tool calls hit without bridge via collapsed position distance", func(t *testing.T) {
		clkP := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 9, 5, 0, 0, time.UTC))
		simP := promptcachesim.NewSimulator(clkP)
		parallelCalls := make([]api.ToolCall, 30)
		for i := range 30 {
			parallelCalls[i] = api.ToolCall{ID: fmt.Sprintf("call_%d", i), Name: "read", Args: map[string]any{"path": fmt.Sprintf("f%d.go", i)}}
		}
		msgsP := []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "h-1", Role: api.MessageRoleUser, Content: historyText},
			{ID: "a-batch", Role: api.MessageRoleAssistant, Content: "batch", ToolCalls: parallelCalls},
		}
		for i := range 30 {
			msgsP = append(msgsP, api.Message{
				ID:         fmt.Sprintf("tr-%d", i),
				Role:       api.MessageRoleTool,
				ToolResult: &api.ToolResult{Tool: "read", ToolCallID: fmt.Sprintf("call_%d", i), Content: fmt.Sprintf("res %d", i)},
			})
		}
		msgsP[len(msgsP)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
		// Re-seed Turn 1 for parallel tool subtest (after clock expiry test above).
		reqP1 := req1
		reqP1.Debug.SessionID = "sess-parallel-30"
		reqP1.ControlCapture = &modelcall.RequestControlCapture{}
		if _, err := captureLLMComplete("anthropic-live", providerprofile.Anthropic(), reqP1, func() (*modelcall.Completion, error) {
			return p.Complete(context.Background(), reqP1)
		}); err != nil {
			t.Fatalf("parallel turn 1 Complete: %v", err)
		}
		reqP := reqP1
		reqP.Messages = msgsP
		reqP.ControlCapture = &modelcall.RequestControlCapture{}

		// Record turn 1 into simP first.
		resP1 := simP.Simulate(promptcachesim.SimRequest{
			Profile:   prof,
			Namespace: promptcachesim.Namespace{RouteID: "anthropic-live", Model: "claude-sonnet-4-6"},
			Parsed:    parsed1,
		})
		clkP.Advance(5 * time.Second)

		// Prepare reqP through real Anthropic adapter: because 30 parallel tool results collapse,
		// ProjectPromptCacheForRoute must NOT spend a bridge slot, yet simP must still READ Turn 1's full prefix!
		reqP.ControlCapture = reqP1.ControlCapture
		projP := providerwire.ProjectPromptCacheForRoute("anthropic-live", reqP, providerprofile.Anthropic().PromptCache, modelinfo.ModelCapabilities{})
		if projP.BridgeConstraint != providerwire.BridgeWithinLookback || projP.BridgeIndex != -1 {
			t.Fatalf("30 parallel tool calls must stay within lookback without bridge, got %+v", projP)
		}
		wireP := p.Prepare(reqP, false)
		rawP, err := json.Marshal(wireP)
		if err != nil {
			t.Fatalf("marshal wireP: %v", err)
		}
		parsedP, err := promptcachesim.ParseAnthropicRequest(rawP, prof, counter, promptcachesim.ParseOptions{})
		if err != nil {
			t.Fatalf("parse wireP: %v", err)
		}
		resP2 := simP.Simulate(promptcachesim.SimRequest{
			Profile:   prof,
			Namespace: promptcachesim.Namespace{RouteID: "anthropic-live", Model: "claude-sonnet-4-6"},
			Parsed:    parsedP,
		})
		if resP2.Billing.Read < resP1.Billing.TotalWrites() {
			t.Fatalf("30 parallel tool calls expected full Turn 1 cache read (%d), got read=%d billing=%+v", resP1.Billing.TotalWrites(), resP2.Billing.Read, resP2.Billing)
		}
	})

	t.Run("captureLLMStream terminal path seeds boundary on success and skips on error", func(t *testing.T) {
		reqStream := req1
		reqStream.Debug.SessionID = "sess-stream-bridge"
		ccStream := &modelcall.RequestControlCapture{}
		ccStream.RecordEmittedHistoryBoundary(1, "h-1")
		reqStream.ControlCapture = ccStream

		// Failed stream must NOT seed boundary.
		chFail, err := captureLLMStream(context.Background(), "anthropic-live", providerprofile.Anthropic(), reqStream, func() (<-chan modelcall.StreamChunk, error) {
			ch := make(chan modelcall.StreamChunk, 1)
			ch <- modelcall.StreamChunk{Err: fmt.Errorf("stream interrupted")}
			close(ch)
			return ch, nil
		})
		if err != nil {
			t.Fatalf("captureLLMStream open: %v", err)
		}
		for range chFail {
		}
		reqNext := req2
		reqNext.Debug.SessionID = "sess-stream-bridge"
		reqNext.ControlCapture = &modelcall.RequestControlCapture{}
		if proj := providerwire.ProjectPromptCacheForRoute("anthropic-live", reqNext, providerprofile.Anthropic().PromptCache, modelinfo.ModelCapabilities{}); proj.BridgeIndex != -1 {
			t.Fatalf("failed stream must not seed prior boundary, got %+v", proj)
		}

		// Successful stream terminal path MUST seed boundary for next send.
		chOK, err := captureLLMStream(context.Background(), "anthropic-live", providerprofile.Anthropic(), reqStream, func() (<-chan modelcall.StreamChunk, error) {
			ch := make(chan modelcall.StreamChunk, 2)
			ch <- modelcall.StreamChunk{Content: "done", Usage: modelcall.TokenUsage{PromptTokens: 7200, CacheCreationInputTokens: 7000, Present: true}}
			close(ch)
			return ch, nil
		})
		if err != nil {
			t.Fatalf("captureLLMStream ok open: %v", err)
		}
		for range chOK {
		}
		projOK := providerwire.ProjectPromptCacheForRoute("anthropic-live", reqNext, providerprofile.Anthropic().PromptCache, modelinfo.ModelCapabilities{})
		if projOK.BridgeConstraint != providerwire.BridgeApplied || projOK.BridgeIndex != 1 {
			t.Fatalf("successful stream terminal path must seed bridge at 1, got %+v", projOK)
		}
	})
}
