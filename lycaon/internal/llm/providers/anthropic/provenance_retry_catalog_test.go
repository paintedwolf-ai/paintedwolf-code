package anthropic_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAnthropicInnerHTTPRetryTracksOneSerializationTwoPhysicalAttempts(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"try again"}}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"id":"msg_1",
			"type":"message",
			"role":"assistant",
			"content":[{"type":"text","text":"ok"}],
			"stop_reason":"end_turn",
			"usage":{"input_tokens":100,"output_tokens":5,"cache_read_input_tokens":80,"cache_creation_input_tokens":20}
		}`))
	}))
	defer srv.Close()

	p := anthropic.New("anthropic-test", srv.URL, "sk-ant-secret-key", []modelinfo.Entry{{ID: "claude-sonnet-4-5"}}).
		WithHTTPRetry(shippedAnthropicRetry(t))
	defer p.CloseIdleConnections()

	capture := &modelcall.RequestControlCapture{Wire: &modelcall.WireCapture{}}
	req := modelcall.CompletionRequest{
		Model:          "claude-sonnet-4-5",
		ControlCapture: capture,
		Messages: []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "u1", Ord: 1, Role: api.MessageRoleUser, Content: "hello"},
			{ID: "a1", Ord: 2, Role: api.MessageRoleAssistant, Content: "calling", ToolCalls: []api.ToolCall{{ID: "c1", Name: "read", Args: map[string]any{"path": "a"}}}},
			{ID: "t1", Ord: 3, Role: api.MessageRoleTool, Content: "done", ToolResult: &api.ToolResult{ToolCallID: "c1", Tool: "read", Content: "done"}},
		},
		Provenance: &modelcall.PromptProvenance{
			Sources: []modelcall.PromptSourceEntry{
				{SourceID: "standing:sys", Tier: modelcall.PromptSourceTierStanding, MessageIndex: 0},
				{SourceID: "history:u1", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 1, OrdThrough: 1, MessageIndex: 1},
				{SourceID: "history:a1", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 2, OrdThrough: 2, MessageIndex: 2},
				{SourceID: "history:t1", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 3, OrdThrough: 3, MessageIndex: 3},
			},
		},
	}

	comp, err := p.Complete(context.Background(), req)
	testutil.FailErr(t, "anthropic Complete with retry", err)
	if comp == nil || comp.Content != "ok" {
		t.Fatalf("unexpected completion: %+v", comp)
	}
	if capture.SerializationCount() != 1 {
		t.Fatalf("SerializationCount = %d, want 1", capture.SerializationCount())
	}
	if capture.PhysicalAttemptCount() != 2 {
		t.Fatalf("PhysicalAttemptCount = %d, want 2", capture.PhysicalAttemptCount())
	}
	attempts := capture.PhysicalAttempts()
	if attempts[0].StatusCode != http.StatusServiceUnavailable || attempts[0].Outcome != modelcall.AttemptOutcomeFailed || attempts[0].Usage != nil {
		t.Fatalf("attempt 1 = %+v", attempts[0])
	}
	if attempts[1].StatusCode != http.StatusOK || attempts[1].Outcome != modelcall.AttemptOutcomeSucceeded || attempts[1].Usage == nil || attempts[1].Usage.CacheReadInputTokens != 80 {
		t.Fatalf("attempt 2 = %+v", attempts[1])
	}
	for _, a := range attempts {
		if _, leaked := a.Headers["X-Api-Key"]; leaked {
			t.Fatal("x-api-key leaked into physical attempt headers")
		}
	}
	// Verify WireCapture kept detached source request (since SerializationCount == 1).
	_, src, wireCount := capture.Wire.Snapshot()
	if wireCount != 1 || src == nil || src.Provenance == nil || len(src.Provenance.WireBlocks) == 0 {
		t.Fatalf("wire capture missing source/provenance: count=%d src=%+v", wireCount, src)
	}
	// Verify 1:N split of assistant message (text + tool_use -> PartCount == 2).
	splitParts := 0
	for _, wb := range src.Provenance.WireBlocks {
		for _, sp := range wb.Sources {
			if sp.SourceID == "history:a1" && sp.PartCount == 2 {
				splitParts++
			}
		}
	}
	if splitParts != 2 {
		t.Fatalf("expected 2 split wire blocks for assistant message a1, got %d (%+v)", splitParts, src.Provenance.WireBlocks)
	}
}

// shippedAnthropicRetry is the anthropic kind's shipped retry policy with the
// catalog capacity schedule, a private rate gate keyed by provider only, no
// capacity coordinator or endpoint gate, and sleeps that return at once.
func shippedAnthropicRetry(t *testing.T) providerretry.ProviderHTTPRetry {
	t.Helper()
	cfg, err := llm.LoadProviderConfig()
	testutil.FailErr(t, "load provider kind catalog", err)
	for _, entry := range cfg.Providers {
		if entry.Kind == "anthropic" {
			return entry.HTTPRetry.Clone().
				BindCapacitySchedule(cfg.Capacity.Retry).
				BindRateGate(providerretry.NewProviderRateGate(t.TempDir()), entry.ID).
				BindClockAndSleep(nil, func(ctx context.Context, _ time.Duration) error { return ctx.Err() }, nil)
		}
	}
	t.Fatal("provider kind catalog has no anthropic entry")
	return providerretry.ProviderHTTPRetry{}
}
