package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// chunkedProvider streams a completion in fixed fragments.
type chunkedProvider struct {
	captureProvider
	fragments     []string
	streamErr     error
	completeCalls int
}

func (c *chunkedProvider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	c.completeCalls++
	return c.captureProvider.Complete(ctx, req)
}

func (c *chunkedProvider) Stream(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	c.last = req
	if c.streamErr != nil {
		return nil, c.streamErr
	}
	ch := make(chan modelcall.StreamChunk, len(c.fragments)+1)
	for _, f := range c.fragments {
		ch <- modelcall.StreamChunk{Content: f}
	}
	ch <- modelcall.StreamChunk{Done: true}
	close(ch)
	return ch, nil
}

func TestSummarizeStreamDeliversDeltasAndFullContent(t *testing.T) {
	provider := &chunkedProvider{
		captureProvider: captureProvider{id: "lite"},
		fragments:       []string{`{"seeds":["https://a.exam`, `ple"],"leads":[]}`},
	}
	r := newTestRegistrySummarizer(t, provider)

	var deltas []string
	out, err := r.SummarizeStream(context.Background(), "system", "user", 100, func(ev StreamEvent) {
		if ev.Delta != "" {
			deltas = append(deltas, ev.Delta)
		}
	})
	testutil.FailErr(t, "SummarizeStream", err)
	if out != `{"seeds":["https://a.example"],"leads":[]}` {
		t.Fatalf("out = %q", out)
	}
	if len(deltas) != 2 || strings.Join(deltas, "") != out {
		t.Fatalf("deltas = %q want full content in order", deltas)
	}
	_ = provider.last.Messages[0].Content
	if provider.last.Think != modelcall.ThinkOff {
		t.Fatalf("request = %+v want TodayLine + ThinkOff parity with Summarize", provider.last)
	}
	if !transcript.HasAuthorityNotice(provider.last.Messages[0]) || provider.last.Messages[1].Content != "user" {
		t.Fatalf("provenance projection = %+v", provider.last.Messages)
	}
	if provider.last.MaxTokens != 100 {
		t.Fatalf("max tokens = %d, want 100", provider.last.MaxTokens)
	}
}

func TestSummarizeStreamOnceReturnsSetupFailure(t *testing.T) {
	provider := &chunkedProvider{
		captureProvider: captureProvider{id: "lite"},
		streamErr:       fmt.Errorf("no stream"),
	}
	r := newTestRegistrySummarizer(t, provider)
	if _, err := r.SummarizeStreamOnce(context.Background(), "system", "user", 100, nil); err == nil {
		t.Fatal("one-attempt stream unexpectedly succeeded")
	}
	if provider.completeCalls != 0 {
		t.Fatalf("blocking calls = %d, want none", provider.completeCalls)
	}
}

func TestSummarizeStreamFallsBackToCompleteOnSetupError(t *testing.T) {
	provider := &chunkedProvider{
		captureProvider: captureProvider{id: "lite"},
		streamErr:       fmt.Errorf("no stream"),
	}
	r := newTestRegistrySummarizer(t, provider)
	out, err := r.SummarizeStream(context.Background(), "system", "user", 100, nil)
	testutil.FailErr(t, "SummarizeStream", err)
	if out != "ok" {
		t.Fatalf("out = %q want blocking-call fallback content", out)
	}
}

func TestSummarizeStreamOpensCircuitOnSilence(t *testing.T) {
	provider := &chunkedProvider{
		captureProvider: captureProvider{id: "lite"},
		streamErr:       &failure.ProviderSilentError{ProviderID: "lite", Model: "lite", Attempts: 1},
	}
	r := newTestRegistrySummarizer(t, provider)
	r.Plane = NewUtilityPlane()
	r.Purpose = "file_briefing"
	r.Class = UtilityClassRequested

	_, err := r.SummarizeStreamOnce(context.Background(), "system", "user", 100, nil)
	if _, ok := failure.AsProviderSilent(err); !ok {
		t.Fatalf("err = %v want silence", err)
	}
	if r.Plane.allowLite() {
		t.Fatal("a silent stream must open the circuit")
	}

	provider.streamErr = nil
	provider.fragments = []string{"should not run"}
	_, err = r.SummarizeStreamOnce(context.Background(), "system", "user", 100, nil)
	if !errors.Is(err, ErrLiteUnavailable) {
		t.Fatalf("second err = %v want unavailable", err)
	}
}

func TestStreamLitePublishesLaneOccupiedCall(t *testing.T) {
	life := &recordingLifecycle{}
	provider := &chunkedProvider{
		captureProvider: captureProvider{id: "lite"},
		fragments:       []string{"hello", " world"},
	}
	r := newTestRegistrySummarizer(t, provider)
	r.Lifecycle = life

	out, err := r.SummarizeStream(occupiedSessionCtx(), "system", "user", 100, nil)
	testutil.FailErr(t, "SummarizeStream", err)
	if out != "hello world" {
		t.Fatalf("out = %q", out)
	}
	if len(life.evs) != 2 {
		t.Fatalf("events = %d want 2: %+v", len(life.evs), life.evs)
	}
	if life.evs[0].Status != api.LLMCallStatusActive || life.evs[1].Status != api.LLMCallStatusOK {
		t.Fatalf("events = %+v", life.evs)
	}
	if life.evs[0].CallID == "" || life.evs[0].CallID != life.evs[1].CallID {
		t.Fatalf("call id mismatch: %+v", life.evs)
	}
}

func TestUtilityTransportsCarryProjectOnlyScreeningIdentity(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			provider := &chunkedProvider{captureProvider: captureProvider{id: "lite"}, fragments: []string{"summary"}}
			summarizer := newTestRegistrySummarizer(t, provider)
			summarizer.ProjectID, summarizer.ProjectDir, summarizer.Purpose = "project-only", "/project-only", "file_briefing"
			var err error
			if stream {
				_, err = summarizer.SummarizeStreamOnce(t.Context(), "system", "user", 100, nil)
			} else {
				_, err = summarizer.Summarize(t.Context(), "system", "user", 100)
			}
			testutil.FailErr(t, "send utility request", err)
			request := provider.last
			if request.Composition != modelcall.CompositionHostUtility || request.Debug.ProjectID != "project-only" ||
				request.Debug.ProjectDir != "/project-only" || request.Debug.Purpose != "file_briefing" || request.Debug.SessionID != "" {
				t.Fatalf("utility request attribution = %+v; composition=%q", request.Debug, request.Composition)
			}
		})
	}
}

func TestBindSummarizerForwardsServiceLifecycle(t *testing.T) {
	life := &recordingLifecycle{}
	svc := &Service{Lifecycle: life}
	sum := svc.BindSummarizer(&RegistrySummarizer{})
	if sum.Lifecycle == nil {
		t.Fatal("BindSummarizer left Lifecycle nil")
	}
	sum.Lifecycle.PublishCall(occupiedSessionCtx(), api.LLMCallEvent{Status: api.LLMCallStatusActive})
	if len(life.evs) != 1 || life.evs[0].Status != api.LLMCallStatusActive {
		t.Fatalf("forwarded events = %+v", life.evs)
	}
}

func TestUtilityAnswerBudgetSurvivesAlwaysOnReasoning(t *testing.T) {
	ctx := context.Background()
	provider := &captureProvider{id: "lite"}
	r := newTestRegistrySummarizer(t, provider)
	sent := func() (int, int) {
		t.Helper()
		_, err := r.Summarize(ctx, "s", "u", 120)
		testutil.FailErr(t, "summarize", err)
		plain := provider.last.MaxTokens
		_, err = r.SummarizeStreamOnce(ctx, "s", "u", 120, func(StreamEvent) {})
		testutil.FailErr(t, "stream", err)
		return plain, provider.last.MaxTokens
	}
	if plain, stream := sent(); plain != 120 || stream != 120 {
		t.Fatalf("a model that can turn reasoning off got extra room: %d %d", plain, stream)
	}
	withThinkingRules(t, []modelinfo.ThinkingRule{{Prefixes: []string{"lite"}, Style: "effort_levels", AlwaysOn: true}})
	low, _ := modelcall.ThinkLow.AnthropicBudget()
	if plain, stream := sent(); plain != 120+low || stream != 120+low {
		t.Fatalf("always-on reasoning got no room beside the answer: %d %d, want %d", plain, stream, 120+low)
	}
}

type scriptStreamProvider struct {
	captureProvider
	chunks []modelcall.StreamChunk
}

func (p *scriptStreamProvider) Stream(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	p.last = req
	ch := make(chan modelcall.StreamChunk, len(p.chunks))
	for _, c := range p.chunks {
		ch <- c
	}
	close(ch)
	return ch, nil
}

func TestSummarizeStreamEmitsResetAndPreservesReportedZeroUsage(t *testing.T) {
	t.Run("reset_before_good_answer_notifies_caller", func(t *testing.T) {
		provider := &scriptStreamProvider{
			captureProvider: captureProvider{id: "lite"},
			chunks: []modelcall.StreamChunk{
				{Content: "abandoned-"},
				{Reset: true},
				{Content: "fresh-"},
				{Content: "answer", Usage: modelcall.TokenUsage{Present: true}, Done: true},
			},
		}
		ledger := &receiptLedgerTracker{}
		r := newTestRegistrySummarizer(t, provider)
		r.Cost = ledger

		var buf strings.Builder
		resets := 0
		out, err := r.SummarizeStream(t.Context(), "sys", "user", 100, func(ev StreamEvent) {
			if ev.Reset {
				resets++
				buf.Reset()
			}
			buf.WriteString(ev.Delta)
		})
		testutil.FailErr(t, "SummarizeStream", err)
		if resets != 1 || out != "fresh-answer" || buf.String() != "fresh-answer" {
			t.Fatalf("resets=%d out=%q buf=%q, want 1 / fresh-answer / fresh-answer", resets, out, buf.String())
		}
		if len(ledger.sources) == 0 || ledger.sources[0] != cost.UsageFromProvider {
			t.Fatalf("reported zero usage source = %v, want %q", ledger.sources, cost.UsageFromProvider)
		}
	})

	t.Run("reset_before_failed_retry_clears_caller_and_returns_empty", func(t *testing.T) {
		provider := &scriptStreamProvider{
			captureProvider: captureProvider{id: "lite"},
			chunks: []modelcall.StreamChunk{
				{Content: "abandoned-partial"},
				{Reset: true},
				{Err: errors.New("second attempt failed")},
			},
		}
		r := newTestRegistrySummarizer(t, provider)

		var buf strings.Builder
		resets := 0
		out, err := r.SummarizeStreamOnce(t.Context(), "sys", "user", 100, func(ev StreamEvent) {
			if ev.Reset {
				resets++
				buf.Reset()
			}
			buf.WriteString(ev.Delta)
		})
		if err == nil {
			t.Fatal("expected stream error after reset")
		}
		if resets != 1 || out != "" || buf.String() != "" {
			t.Fatalf("resets=%d out=%q buf=%q, want 1 / empty / empty", resets, out, buf.String())
		}
	})

	t.Run("reset_without_usage_preserves_first_attempt_usage_on_second_failure", func(t *testing.T) {
		provider := &scriptStreamProvider{
			captureProvider: captureProvider{id: "lite"},
			chunks: []modelcall.StreamChunk{
				{Content: "first-attempt", Usage: modelcall.TokenUsage{PromptTokens: 40, CompletionTokens: 12, Present: true}},
				{Reset: true},
				{Err: errors.New("second attempt failed")},
			},
		}
		ledger := &receiptLedgerTracker{}
		r := newTestRegistrySummarizer(t, provider)
		r.Cost = ledger

		out, err := r.SummarizeStreamOnce(t.Context(), "sys", "user", 100, nil)
		if err == nil {
			t.Fatal("expected stream error after reset")
		}
		if out != "" {
			t.Fatalf("out = %q, want empty after reset and failed retry", out)
		}
		if len(ledger.sources) == 0 || ledger.sources[0] != cost.UsageFromProvider {
			t.Fatalf("usage source = %v, want %q preserving first attempt usage", ledger.sources, cost.UsageFromProvider)
		}
		if len(ledger.events) == 0 || ledger.events[0].PromptTokens != 40 || ledger.events[0].CompletionTokens != 12 {
			t.Fatalf("recorded usage events = %+v, want PromptTokens=40 CompletionTokens=12", ledger.events)
		}
	})
}
