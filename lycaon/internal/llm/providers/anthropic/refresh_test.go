package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAnthropicRefreshSendsZeroMaxTokensNoRetryAndSkipsEmptyRepair(t *testing.T) {
	var hits atomic.Int32
	var gotMaxTokens int
	var gotStream bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var body struct {
			MaxTokens int  `json:"max_tokens"`
			Stream    bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		gotMaxTokens = body.MaxTokens
		gotStream = body.Stream
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":[],"stop_reason":"max_tokens","usage":{"input_tokens":10,"output_tokens":0,"cache_read_input_tokens":10000,"cache_creation_input_tokens":0}}`))
	}))
	defer srv.Close()

	p := New("anthropic", srv.URL, "k", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).
		WithPromptCache(providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheExplicitBreakpoints})
	t.Cleanup(p.CloseIdleConnections)

	thinkOff := false
	req := modelcall.CompletionRequest{
		Model:            "claude-sonnet-4-6",
		MaxTokens:        4096, // refresh must override to 0 on the wire
		ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
		Debug:            modelcall.RequestDebug{SessionID: "s1", Purpose: modelcall.DispatchPurposeRefresh},
		Messages: []api.Message{
			{Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{Role: api.MessageRoleUser, Content: "history", PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
		ControlCapture: &modelcall.RequestControlCapture{},
	}

	if ok, reason := p.CheckRefreshEligibility(req); !ok {
		t.Fatalf("expected refresh eligible, got reason=%q", reason)
	}
	comp, err := p.Complete(context.Background(), req)
	if err != nil {
		t.Fatalf("refresh Complete must not trigger empty-completion error, got: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 physical attempt, got %d", hits.Load())
	}
	if gotMaxTokens != 0 || gotStream {
		t.Fatalf("expected non-streaming max_tokens=0, got max_tokens=%d stream=%v", gotMaxTokens, gotStream)
	}
	if comp.Usage.CacheReadInputTokens != 10000 || comp.Usage.CompletionTokens != 0 {
		t.Fatalf("unexpected refresh usage: %+v", comp.Usage)
	}
}

func TestAnthropicRefreshDoesNotRetryOnProviderRejection(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"busy"}}`))
	}))
	defer srv.Close()

	p := New("anthropic", srv.URL, "k", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).
		WithPromptCache(providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheExplicitBreakpoints})
	t.Cleanup(p.CloseIdleConnections)
	req := modelcall.CompletionRequest{
		Model: "claude-sonnet-4-6",
		Debug: modelcall.RequestDebug{SessionID: "s1", Purpose: modelcall.DispatchPurposeRefresh},
		Messages: []api.Message{
			{Role: api.MessageRoleUser, Content: "history", PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
	}
	if _, err := p.Complete(context.Background(), req); err == nil {
		t.Fatal("expected error on 429 rejection")
	}
	if hits.Load() != 1 {
		t.Fatalf("refresh must never auto-retry on 429, got %d hits", hits.Load())
	}
}

func refreshOnlyRequest() modelcall.CompletionRequest {
	return modelcall.CompletionRequest{
		Model: "claude-sonnet-4-6",
		Debug: modelcall.RequestDebug{SessionID: "s1", Purpose: modelcall.DispatchPurposeRefresh},
		Messages: []api.Message{
			{Role: api.MessageRoleUser, Content: "history", PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
		ControlCapture: &modelcall.RequestControlCapture{},
	}
}

// A refresh 429 reaches the shared adaptive gate, and a refresh while that
// gate is cooling sends nothing.
func TestAnthropicRefreshReportsRateLimitAndHoldsWhileAdmissionIsClosed(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"busy"}}`))
	}))
	defer srv.Close()
	policy := providerretry.ProviderHTTPRetry{
		RateLimit:   &providerretry.ProviderRatePolicy{Adaptive: true, Scope: "provider", InitialMs: 60000, MaxBackoffMs: 120000, RecoverySuccesses: 1},
		Statuses:    []int{http.StatusTooManyRequests},
		WaitHeaders: []string{"Retry-After"},
	}.BindRateGate(providerretry.NewProviderRateGate(""), srv.URL)
	p := New("anthropic", srv.URL, "k", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).
		WithPromptCache(providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheExplicitBreakpoints}).
		WithHTTPRetry(policy)
	t.Cleanup(p.CloseIdleConnections)

	_, err := p.Complete(context.Background(), refreshOnlyRequest())
	if _, ok := failure.AsProviderRateLimited(err); !ok || hits.Load() != 1 {
		t.Fatalf("first refresh err = %v after %d sends", err, hits.Load())
	}
	_, err = p.Complete(context.Background(), refreshOnlyRequest())
	if !errors.Is(err, providerretry.ErrAdmissionClosed) || hits.Load() != 1 {
		t.Fatalf("refresh during cooldown err = %v after %d sends", err, hits.Load())
	}
}

type recordingCapacityCoordinator struct{ reserved atomic.Int32 }

func (c *recordingCapacityCoordinator) ReserveWakeupWithin(_, _ string, desired, _ time.Time, _ bool) (time.Time, bool) {
	c.reserved.Add(1)
	return desired, true
}
func (c *recordingCapacityCoordinator) ReleaseWakeup(string, string, time.Time) {}

// A refresh that meets an overload makes one attempt and reserves no capacity
// wakeup, even under a capacity schedule that would retry a foreground call.
func TestAnthropicRefreshOverloadMakesOneAttemptWithoutReservingWakeups(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(providerretry.HTTPStatusAnthropicOverloaded)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`))
	}))
	defer srv.Close()
	coordinator := &recordingCapacityCoordinator{}
	policy := providerretry.ProviderHTTPRetry{
		Statuses:    []int{http.StatusTooManyRequests},
		WaitHeaders: []string{"Retry-After"},
		Capacity:    &providerretry.ProviderCapacityMapping{Statuses: []int{providerretry.HTTPStatusAnthropicOverloaded}},
	}.BindCapacitySchedule(providerretry.CapacityRetrySchedule{WindowMs: 300000, InitialBackoffMs: 2000, MaxBackoffMs: 60000}).
		BindCapacityCoordinator(coordinator)
	p := New("anthropic", srv.URL, "k", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).
		WithPromptCache(providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheExplicitBreakpoints}).
		WithHTTPRetry(policy)
	t.Cleanup(p.CloseIdleConnections)

	_, err := p.Complete(context.Background(), refreshOnlyRequest())
	if _, ok := failure.AsProviderOverloaded(err); !ok {
		t.Fatalf("overloaded refresh err = %v", err)
	}
	if hits.Load() != 1 || coordinator.reserved.Load() != 0 {
		t.Fatalf("overloaded refresh sent %d times and reserved %d wakeups", hits.Load(), coordinator.reserved.Load())
	}
}
