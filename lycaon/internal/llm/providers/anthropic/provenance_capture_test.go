package anthropic

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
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

	p := New("anthropic-test", srv.URL, "sk-ant-secret-key", []modelinfo.Entry{{ID: "claude-sonnet-4-5"}}).
		WithHTTPRetry(hostedAnthropicRetry(t))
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

// hostedAnthropicRetry is the shipped hosted-anthropic retry profile under the
// host capacity schedule, with its own rate gate and the capacity wait skipped.
func hostedAnthropicRetry(t *testing.T) providerretry.ProviderHTTPRetry {
	return providerretry.ProviderHTTPRetry{
		RateLimit:   &providerretry.ProviderRatePolicy{Scope: "provider", InitialMs: 5000, MaxBackoffMs: 300000, RecoverySuccesses: 4},
		MaxRetries:  2,
		MaxWaitMs:   60000,
		BackoffMs:   []int{1000, 2000},
		Statuses:    []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusGatewayTimeout},
		WaitHeaders: []string{"Retry-After"},
		Capacity:    &providerretry.ProviderCapacityMapping{Statuses: []int{http.StatusServiceUnavailable, 529}, WaitHeaders: []string{"Retry-After"}},
	}.BindRateGate(providerretry.NewProviderRateGate(t.TempDir()), "").
		BindCapacitySchedule(providerretry.DefaultCapacityRetrySchedule()).
		BindClockAndSleep(nil, func(ctx context.Context, _ time.Duration) error { return ctx.Err() }, nil)
}

func TestAnthropicCanceledBeforeSendRecordsZeroPhysicalAttempts(t *testing.T) {
	p := New("anthropic-test", "http://127.0.0.1:1", "sk-ant-secret", []modelinfo.Entry{{ID: "claude-sonnet-4-5"}})
	defer p.CloseIdleConnections()
	capture := &modelcall.RequestControlCapture{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := p.Complete(ctx, modelcall.CompletionRequest{
		Model:          "claude-sonnet-4-5",
		ControlCapture: capture,
		Messages:       []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
	})
	if err == nil {
		t.Fatal("expected canceled error")
	}
	if capture.SerializationCount() != 1 {
		t.Fatalf("SerializationCount = %d, want 1", capture.SerializationCount())
	}
	if capture.PhysicalAttemptCount() != 0 {
		t.Fatalf("PhysicalAttemptCount = %d, want 0", capture.PhysicalAttemptCount())
	}
}

func TestAnthropicStream429RetryBindsStreamedUsageToAttemptTwo(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":50,\"cache_read_input_tokens\":120,\"cache_creation_input_tokens\":30}}}\n\n" +
				"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"streamed\"}}\n\n" +
				"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":9}}\n\n" +
				"data: {\"type\":\"message_stop\"}\n\n",
		))
	}))
	defer srv.Close()

	p := New("anthropic-test", srv.URL, "sk-ant-secret", []modelinfo.Entry{{ID: "claude-sonnet-4-5"}}).
		WithHTTPRetry(providerretry.ProviderHTTPRetry{
			MaxRetries: 2,
			BackoffMs:  []int{1, 2},
			Statuses:   []int{http.StatusTooManyRequests},
		})
	defer p.CloseIdleConnections()

	capture := &modelcall.RequestControlCapture{}
	ch, err := p.Stream(context.Background(), modelcall.CompletionRequest{
		Model:          "claude-sonnet-4-5",
		ControlCapture: capture,
		Messages:       []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
	})
	testutil.FailErr(t, "anthropic Stream with 429 retry", err)
	for range ch {
	}

	if capture.SerializationCount() != 1 || capture.PhysicalAttemptCount() != 2 {
		t.Fatalf("counts = (%d, %d), want (1, 2)", capture.SerializationCount(), capture.PhysicalAttemptCount())
	}
	attempts := capture.PhysicalAttempts()
	if attempts[0].StatusCode != http.StatusTooManyRequests || attempts[0].Usage != nil {
		t.Fatalf("attempt 1 contaminated: %+v", attempts[0])
	}
	if attempts[1].Outcome != modelcall.AttemptOutcomeSucceeded || attempts[1].Usage == nil ||
		attempts[1].Usage.CacheReadInputTokens != 120 || attempts[1].Usage.CacheCreationInputTokens != 30 ||
		attempts[1].Usage.CompletionTokens != 9 || attempts[1].Usage.Incomplete {
		t.Fatalf("attempt 2 streamed usage = %+v", attempts[1])
	}
}

func TestAnthropicStreamCancelAfterPartialUsageMarksIncomplete(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":50,\"cache_read_input_tokens\":100}}}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	p := New("anthropic-test", srv.URL, "sk-ant-secret", []modelinfo.Entry{{ID: "claude-sonnet-4-5"}})
	defer p.CloseIdleConnections()

	ctx, cancel := context.WithCancel(context.Background())
	capture := &modelcall.RequestControlCapture{}
	ch, err := p.Stream(ctx, modelcall.CompletionRequest{
		Model:          "claude-sonnet-4-5",
		ControlCapture: capture,
		Messages:       []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
	})
	testutil.FailErr(t, "anthropic Stream open", err)
	<-started
	// Read the partial usage chunk, then cancel before message_stop.
	<-ch
	cancel()
	for range ch {
	}

	attempts := capture.PhysicalAttempts()
	if len(attempts) != 1 {
		t.Fatalf("expected 1 physical attempt, got %d", len(attempts))
	}
	if attempts[0].Outcome != modelcall.AttemptOutcomeCanceled {
		t.Fatalf("outcome = %q, want canceled", attempts[0].Outcome)
	}
	if attempts[0].Usage == nil || !attempts[0].Usage.Incomplete || attempts[0].Usage.CacheReadInputTokens != 100 {
		t.Fatalf("partial canceled usage = %+v", attempts[0].Usage)
	}
}

func TestAnthropicRealDispatchPopulatesWireBlocksAndIsolatesCoalescedNeighbors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":50,"output_tokens":3,"cache_creation_input_tokens":50}}`))
	}))
	defer srv.Close()

	p := New("anthropic-test", srv.URL, "sk-ant-secret", []modelinfo.Entry{{ID: "claude-sonnet-4-5"}})
	defer p.CloseIdleConnections()

	dispatch := func(u1Text string) *modelcall.RequestControlCapture {
		cap := &modelcall.RequestControlCapture{}
		msgs := []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "u1", Role: api.MessageRoleUser, Ord: 1, Content: u1Text},
			{ID: "u2", Role: api.MessageRoleUser, Ord: 2, Content: "neighbor-unchanged", PromptCacheBreakpoint: api.PromptCacheTierHistory},
		}
		prov := &modelcall.PromptProvenance{
			Sources: []modelcall.PromptSourceEntry{
				{SourceID: "standing:sys", Tier: modelcall.PromptSourceTierStanding, RowKind: "system", MessageIndex: 0},
				{SourceID: "history:u1", Tier: modelcall.PromptSourceTierHistory, RowKind: "user", OrdFrom: 1, OrdThrough: 1, MessageIndex: 1},
				{SourceID: "history:u2", Tier: modelcall.PromptSourceTierHistory, RowKind: "user", OrdFrom: 2, OrdThrough: 2, MessageIndex: 2},
			},
		}
		req := modelcall.CompletionRequest{
			Model:          "claude-sonnet-4-5",
			Messages:       msgs,
			Provenance:     prov,
			ControlCapture: cap,
		}
		_, err := p.Complete(context.Background(), req)
		testutil.FailErr(t, "anthropic Complete", err)
		return cap
	}

	cap1 := dispatch("first-v1")
	cap2 := dispatch("first-v2")
	wb1 := cap1.Provenance().WireBlocks
	wb2 := cap2.Provenance().WireBlocks
	if len(wb1) != 3 || len(wb2) != 3 {
		t.Fatalf("expected 3 WireBlocks (1 system + 2 coalesced user blocks), got %d and %d", len(wb1), len(wb2))
	}
	if wb1[1].ContentDigest == wb2[1].ContentDigest {
		t.Fatalf("edited coalesced block u1 digest did not change")
	}
	if wb1[2].ContentDigest == ([32]byte{}) || wb1[2].ContentDigest != wb2[2].ContentDigest {
		t.Fatalf("unchanged coalesced neighbor u2 digest changed or zero: %x vs %x", wb1[2].ContentDigest, wb2[2].ContentDigest)
	}
}
