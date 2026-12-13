package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

func TestCaptureLLMCompleteWritesTiming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		logPath := filepath.Join(dir, "complete.jsonl")
		t.Setenv("LYCAON_LLM_DEBUG", "1")
		t.Setenv("LYCAON_LLM_DEBUG_FILE", logPath)
		observability.CloseLLMDebug()

		req := modelcall.CompletionRequest{Model: "mock", Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}}}
		if _, err := captureLLMComplete("mock", providerprofile.Default(), req, func() (*modelcall.Completion, error) {
			time.Sleep(5 * time.Millisecond)
			return &modelcall.Completion{Content: "ok"}, nil
		}); err != nil {
			t.Fatalf("captureLLMComplete: %v", err)
		}
		data, err := os.ReadFile(logPath)
		if err != nil || len(data) == 0 {
			t.Fatalf("read log: %v len=%d", err, len(data))
		}
	})
}

// A utility complete with a Purpose label logs one self-attributing row under
// that label — no second feature-level row.
func TestCaptureLLMCompletePurposeLabel(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "purpose.jsonl")
	t.Setenv("LYCAON_LLM_DEBUG", "1")
	t.Setenv("LYCAON_LLM_DEBUG_FILE", logPath)
	observability.CloseLLMDebug()

	req := modelcall.CompletionRequest{
		Model:    "mock",
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}},
		Debug: modelcall.RequestDebug{
			SessionID: "sess-1",
			AgentType: "explore_readonly",
			Purpose:   "curate",
		},
	}
	if _, err := captureLLMComplete("mock", providerprofile.Default(), req, func() (*modelcall.Completion, error) {
		return &modelcall.Completion{Content: "ok", Usage: modelcall.TokenUsage{PromptTokens: 7, CompletionTokens: 3}}, nil
	}); err != nil {
		t.Fatalf("captureLLMComplete: %v", err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil || len(data) == 0 {
		t.Fatalf("read log: %v len=%d", err, len(data))
	}
	var entry struct {
		Call      string `json:"call"`
		SessionID string `json:"session_id"`
		AgentType string `json:"agent_type"`
		Usage     *struct {
			PromptTokens int `json:"prompt_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data[:len(data)-1], &entry); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if entry.Call != "curate" {
		t.Fatalf("call = %q want curate", entry.Call)
	}
	if entry.SessionID != "sess-1" || entry.AgentType != "explore_readonly" {
		t.Fatalf("attribution = %q/%q", entry.SessionID, entry.AgentType)
	}
	if entry.Usage == nil || entry.Usage.PromptTokens != 7 {
		t.Fatalf("usage = %+v want prompt_tokens 7", entry.Usage)
	}
}

func TestCaptureLLMStreamWritesTimingAfterCollect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		logPath := filepath.Join(dir, "stream.jsonl")
		t.Setenv("LYCAON_LLM_DEBUG", "1")
		t.Setenv("LYCAON_LLM_DEBUG_FILE", logPath)
		observability.CloseLLMDebug()

		req := modelcall.CompletionRequest{
			Model: "mock",
			Messages: []api.Message{{
				Role:    api.MessageRoleUser,
				Content: "hello",
			}},
		}
		ch, err := captureLLMStream(t.Context(), "mock", providerprofile.Default(), req, func() (<-chan modelcall.StreamChunk, error) {
			inner := make(chan modelcall.StreamChunk, 2)
			go func() {
				defer close(inner)
				time.Sleep(20 * time.Millisecond)
				inner <- modelcall.StreamChunk{Content: "tok"}
				time.Sleep(15 * time.Millisecond)
				inner <- modelcall.StreamChunk{Done: true}
			}()
			return inner, nil
		})
		if err != nil {
			t.Fatalf("captureLLMStream: %v", err)
		}
		_, _, _ = modelcall.CollectStream(ch)

		var data []byte
		testutil.WaitFor(t, "the capture log is written", func() bool {
			var err error
			data, err = os.ReadFile(logPath)
			return err == nil && len(data) > 0
		})
		var entry struct {
			Call       string `json:"call"`
			DurationMs int64  `json:"duration_ms"`
			TTFTMs     int64  `json:"ttft_ms"`
		}
		if err := json.Unmarshal(data[:len(data)-1], &entry); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if entry.Call != "stream" {
			t.Fatalf("call = %q", entry.Call)
		}
		if entry.TTFTMs <= 0 || entry.DurationMs <= entry.TTFTMs {
			t.Fatalf("timing = duration %d ttft %d", entry.DurationMs, entry.TTFTMs)
		}
	})
}

// A stream that never opens (provider HTTP/dial error) must still leave a capture entry.
func TestCaptureLLMStreamRecordsOpenError(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "stream-open-err.jsonl")
	t.Setenv("LYCAON_LLM_DEBUG", "1")
	t.Setenv("LYCAON_LLM_DEBUG_FILE", logPath)
	observability.CloseLLMDebug()

	req := modelcall.CompletionRequest{Model: "mock", Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}}}
	_, err := captureLLMStream(t.Context(), "mock", providerprofile.Default(), req, func() (<-chan modelcall.StreamChunk, error) {
		return nil, errors.New("ollama: chat HTTP 500: model overloaded")
	})
	if err == nil {
		t.Fatal("expected stream open error")
	}
	if got := captureErrorField(t, logPath); got != "ollama: chat HTTP 500: model overloaded" {
		t.Fatalf("captured error = %q", got)
	}
}

// A forwarded mid-stream error chunk must be logged as an error, not a clean success.
func TestCaptureLLMStreamRecordsMidStreamError(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "stream-mid-err.jsonl")
	t.Setenv("LYCAON_LLM_DEBUG", "1")
	t.Setenv("LYCAON_LLM_DEBUG_FILE", logPath)
	observability.CloseLLMDebug()

	req := modelcall.CompletionRequest{Model: "mock", Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}}}
	ch, err := captureLLMStream(t.Context(), "mock", providerprofile.Default(), req, func() (<-chan modelcall.StreamChunk, error) {
		inner := make(chan modelcall.StreamChunk, 2)
		go func() {
			defer close(inner)
			inner <- modelcall.StreamChunk{Content: "tok"}
			inner <- modelcall.StreamChunk{Err: errors.New("ollama: unexpected EOF"), Done: true}
		}()
		return inner, nil
	})
	if err != nil {
		t.Fatalf("captureLLMStream: %v", err)
	}
	for range ch {
	}
	var got string
	testutil.WaitFor(t, "the capture records the stream error", func() bool {
		got = captureErrorField(t, logPath)
		return got != ""
	})
	if got != "ollama: unexpected EOF" {
		t.Fatalf("captured error = %q", got)
	}
}

// A RegistrySummarizer with Purpose set labels its blocking capture row with
// that purpose instead of the generic "complete".
func TestRegistrySummarizerPurposeLabelsCompleteCapture(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "summarizer-complete.jsonl")
	t.Setenv("LYCAON_LLM_DEBUG", "1")
	t.Setenv("LYCAON_LLM_DEBUG_FILE", logPath)
	observability.CloseLLMDebug()

	provider := &captureProvider{id: "lite"}
	r := newTestRegistrySummarizer(t, wrapProviderIfDebug(provider))
	r.Purpose = "compaction"

	_, err := r.Summarize(context.Background(), "system", "user", 100)
	testutil.FailErr(t, "Summarize", err)
	if provider.last.Debug.Purpose != "compaction" {
		t.Fatalf("request purpose = %q want compaction", provider.last.Debug.Purpose)
	}
	if got := captureCallField(t, logPath); got != "compaction" {
		t.Fatalf("call = %q want compaction", got)
	}
}

// A RegistrySummarizer with Purpose set labels its stream capture row with
// that purpose instead of the generic "stream".
func TestRegistrySummarizerPurposeLabelsStreamCapture(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "summarizer-stream.jsonl")
	t.Setenv("LYCAON_LLM_DEBUG", "1")
	t.Setenv("LYCAON_LLM_DEBUG_FILE", logPath)
	observability.CloseLLMDebug()

	provider := &chunkedProvider{
		captureProvider: captureProvider{id: "lite"},
		fragments:       []string{"streamed summary"},
	}
	r := newTestRegistrySummarizer(t, wrapProviderIfDebug(provider))
	r.Purpose = "seed_pick"

	out, err := r.SummarizeStream(context.Background(), "system", "user", 100, nil)
	testutil.FailErr(t, "SummarizeStream", err)
	if out != "streamed summary" {
		t.Fatalf("out = %q", out)
	}
	if provider.last.Debug.Purpose != "seed_pick" {
		t.Fatalf("request purpose = %q want seed_pick", provider.last.Debug.Purpose)
	}
	// The stream capture row is written asynchronously after the provider
	// channel drains.
	var got string
	testutil.WaitFor(t, "the capture records the call purpose", func() bool {
		got = captureCallField(t, logPath)
		return got != ""
	})
	if got != "seed_pick" {
		t.Fatalf("call = %q want seed_pick", got)
	}
}

func captureCallField(t *testing.T, logPath string) string {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil || len(data) == 0 {
		return ""
	}
	var entry struct {
		Call string `json:"call"`
	}
	if err := json.Unmarshal(data[:len(data)-1], &entry); err != nil {
		t.Fatalf("unmarshal capture: %v", err)
	}
	return entry.Call
}

func captureErrorField(t *testing.T, logPath string) string {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil || len(data) == 0 {
		return ""
	}
	var entry struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(data[:len(data)-1], &entry); err != nil {
		t.Fatalf("unmarshal capture: %v", err)
	}
	return entry.Error
}

func TestCaptureEmptyCompletionRetainsProtocolFacts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "response.jsonl")
	t.Setenv("LYCAON_LLM_DEBUG", "1")
	t.Setenv("LYCAON_LLM_DEBUG_FILE", path)
	observability.CloseLLMDebug()
	t.Cleanup(observability.CloseLLMDebug)
	_, responseErr := captureLLMComplete("fixture", providerprofile.Default(), modelcall.CompletionRequest{Model: "candidate"}, func() (*modelcall.Completion, error) {
		return nil, &failure.ProviderEmptyCompletionError{Terminal: true, Retryable: false, Attempts: 2, Reason: "content_filter"}
	})
	if responseErr == nil {
		t.Fatal("provider failure disappeared")
	}
	data, err := os.ReadFile(path)
	testutil.FailErr(t, "read protocol capture", err)
	var entry struct {
		Empty *observability.LLMEmptyCompletionCapture `json:"empty_completion"`
	}
	testutil.FailErr(t, "decode protocol capture", json.Unmarshal(data, &entry))
	if entry.Empty == nil || !entry.Empty.Terminal || entry.Empty.Retryable || entry.Empty.Attempts != 2 || entry.Empty.Reason != "content_filter" {
		t.Fatalf("protocol facts = %+v", entry.Empty)
	}
}

func TestCaptureLLMStreamPostDrainCancelDoesNotMarkPromptCacheFailed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		logPath := filepath.Join(dir, "requests.jsonl")
		cachePath := filepath.Join(dir, "prompt-cache-observability.jsonl")
		t.Setenv("LYCAON_LLM_DEBUG", "1")
		t.Setenv("LYCAON_LLM_DEBUG_FILE", logPath)
		observability.CloseLLMDebug()
		t.Cleanup(observability.CloseLLMDebug)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req := modelcall.CompletionRequest{
			Model: "mock",
			Messages: []api.Message{
				{Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
				{Role: api.MessageRoleUser, Content: "hello", PromptCacheBreakpoint: api.PromptCacheTierHistory},
			},
			Debug: modelcall.RequestDebug{SessionID: "stream-cancel-after-done"},
		}
		profile := providerprofile.Together()
		ch, err := captureLLMStream(ctx, "together", profile, req, func() (<-chan modelcall.StreamChunk, error) {
			inner := make(chan modelcall.StreamChunk)
			go func() {
				inner <- modelcall.StreamChunk{
					Content: "ok",
					Usage:   modelcall.TokenUsage{Present: true, PromptTokens: 1000, CompletionTokens: 10, CacheReadInputTokens: 800},
					Done:    true,
				}
				time.Sleep(25 * time.Millisecond)
				close(inner)
			}()
			return inner, nil
		})
		testutil.FailErr(t, "captureLLMStream", err)
		for chunk := range ch {
			if chunk.Done {
				// Callers cancel the stream context as soon as the terminal chunk arrives.
				cancel()
				break
			}
		}

		var data []byte
		testutil.WaitFor(t, "the prompt cache record is written", func() bool {
			var readErr error
			data, readErr = os.ReadFile(cachePath)
			return readErr == nil && len(data) > 0
		})
		var obs observability.PromptCacheObservation
		testutil.FailErr(t, "decode cache observation", json.Unmarshal(data[:len(data)-1], &obs))
		if obs.Comparison == "request_failed" {
			t.Fatalf("completed stream marked request_failed after consumer cancel: %+v", obs)
		}
	})
}

func TestCaptureLLMStreamAbandonedMidStreamMarksPromptCacheFailed(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "requests.jsonl")
	cachePath := filepath.Join(dir, "prompt-cache-observability.jsonl")
	t.Setenv("LYCAON_LLM_DEBUG", "1")
	t.Setenv("LYCAON_LLM_DEBUG_FILE", logPath)
	observability.CloseLLMDebug()
	t.Cleanup(observability.CloseLLMDebug)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := modelcall.CompletionRequest{
		Model: "mock",
		Messages: []api.Message{
			{Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{Role: api.MessageRoleUser, Content: "hello", PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
		Debug: modelcall.RequestDebug{SessionID: "stream-abandoned-mid-flight"},
	}
	profile := providerprofile.Together()
	// Together ships without a cache policy; attach one so the observation
	// comparison is meaningful rather than vacuously "uncached".
	profile.PromptCache = providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
	// More chunks than the capture output buffer holds, so a consumer that
	// stops reading strands the capture goroutine on a send.
	ch, err := captureLLMStream(ctx, "together", profile, req, func() (<-chan modelcall.StreamChunk, error) {
		inner := make(chan modelcall.StreamChunk)
		go func() {
			defer close(inner)
			for range 80 {
				inner <- modelcall.StreamChunk{Content: "x"}
			}
		}()
		return inner, nil
	})
	testutil.FailErr(t, "captureLLMStream", err)
	<-ch
	// Abandon the stream: the consumer stops reading and cancels, so the
	// capture goroutine drains the rest and records the partial response.
	cancel()

	var data []byte
	testutil.WaitFor(t, "the prompt cache record is written", func() bool {
		var readErr error
		data, readErr = os.ReadFile(cachePath)
		return readErr == nil && len(data) > 0
	})
	var obs observability.PromptCacheObservation
	testutil.FailErr(t, "decode cache observation", json.Unmarshal(data[:len(data)-1], &obs))
	if obs.Comparison != "request_failed" {
		t.Fatalf("abandoned stream was not marked request_failed: %+v", obs)
	}
}

func TestLLMCaptureRecordsBoundedRouteAndArgDiagnostics(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "llm-requests.jsonl")
	t.Setenv("LYCAON_LLM_DEBUG", "1")
	t.Setenv("LYCAON_LLM_DEBUG_FILE", path)
	observability.CloseLLMDebug()
	t.Cleanup(observability.CloseLLMDebug)

	commandTool := tools.ToolMeta{
		Name: "command",
		ArgsSchema: map[string]any{
			"type":     "object",
			"required": []string{"command"},
		},
	}
	zeroArgTool := tools.ToolMeta{
		Name: "status",
		ArgsSchema: map[string]any{
			"type": "object",
		},
	}

	// Interrupted stream still captures generation_id and route_provider.
	ch, err := captureLLMStream(context.Background(), "openrouter-1", providerprofile.Openrouter(), modelcall.CompletionRequest{
		Model: "qwen/qwen4-35b-a3b",
		Tools: []tools.ToolMeta{commandTool},
	}, func() (<-chan modelcall.StreamChunk, error) {
		out := make(chan modelcall.StreamChunk, 2)
		out <- modelcall.StreamChunk{Content: "partial", RouteProvider: "Morph", GenerationID: "gen-int-1"}
		out <- modelcall.StreamChunk{RouteProvider: "Morph", GenerationID: "gen-int-1", Err: errors.New("stream interrupted"), Done: true}
		close(out)
		return out, nil
	})
	testutil.FailErr(t, "captureLLMStream", err)
	for range ch {
	}

	// Complete with one invalid empty command and one legitimate zero-arg tool, no route metadata.
	emptyCmd := api.ToolCall{ID: "call-empty", Name: "command", Args: map[string]any{}}
	validZero := api.ToolCall{ID: "call-zero", Name: "status", Args: map[string]any{}}
	_, err = captureLLMComplete("local-1", providerprofile.Profile{}, modelcall.CompletionRequest{
		Model: "local-model",
		Tools: []tools.ToolMeta{commandTool, zeroArgTool},
	}, func() (*modelcall.Completion, error) {
		return &modelcall.Completion{
			ToolCalls: []api.ToolCall{emptyCmd, validZero},
			ToolArgsDiagnostics: map[string]toolcontract.ToolCallArgsDiagnostic{
				emptyCmd.ID:  {RawBytes: 2, ParseOutcome: "empty_object"},
				validZero.ID: {RawBytes: 2, ParseOutcome: "empty_object"},
			},
		}, nil
	})
	testutil.FailErr(t, "captureLLMComplete", err)
	observability.CloseLLMDebug()

	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read capture", err)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2: %s", len(lines), string(raw))
	}

	var first map[string]any
	testutil.FailErr(t, "unmarshal line 0", json.Unmarshal([]byte(lines[0]), &first))
	if first["route_provider"] != "Morph" || first["generation_id"] != "gen-int-1" {
		t.Fatalf("line 0 route=(%v,%v), want (Morph,gen-int-1)", first["route_provider"], first["generation_id"])
	}

	var second struct {
		RouteProvider string                              `json:"route_provider"`
		GenerationID  string                              `json:"generation_id"`
		Completion    *observability.LLMCompletionCapture `json:"completion"`
	}
	testutil.FailErr(t, "unmarshal line 1", json.Unmarshal([]byte(lines[1]), &second))
	if second.RouteProvider != "" || second.GenerationID != "" {
		t.Fatalf("non-openrouter row unexpectedly set route metadata: %+v", second)
	}
	if second.Completion == nil || len(second.Completion.ToolCalls) != 2 {
		t.Fatalf("unexpected completion tool calls: %+v", second.Completion)
	}
	cmdDiag := second.Completion.ToolCalls[0]
	if cmdDiag.RawArgsBytes == nil || *cmdDiag.RawArgsBytes != 2 || cmdDiag.ArgsParseOutcome != "empty_object" || cmdDiag.RequiredFieldsPresent == nil || *cmdDiag.RequiredFieldsPresent {
		t.Fatalf("expected diagnostic fields on missing-required command call, got %+v", cmdDiag)
	}
	zeroDiag := second.Completion.ToolCalls[1]
	if zeroDiag.RawArgsBytes != nil || zeroDiag.ArgsParseOutcome != "" || zeroDiag.RequiredFieldsPresent != nil {
		t.Fatalf("expected no diagnostic fields on legitimate zero-arg tool, got %+v", zeroDiag)
	}
}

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
			"usage":{"input_tokens":0,"output_tokens":12,"cache_creation_input_tokens":7000,"cache_read_input_tokens":0}
		}`))
	}))
	defer srv.Close()

	anthropicProf := providerprofile.Anthropic()
	anthropicProf.PromptCache = providerprofile.PromptCachePolicy{
		Profile: "anthropic",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}

	p := anthropic.New("anthropic-live", srv.URL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).WithPromptCache(anthropicProf.PromptCache)
	t.Cleanup(p.CloseIdleConnections)

	thinkOff := false
	standingText := strings.Repeat("standing policy section for prompt cache minimum threshold. ", 260)
	historyText := strings.Repeat("initial fitted history context for bridge lookup verification. ", 120)

	// Turn 1: real Complete through captureLLMComplete WITHOUT manual seeding
	// and WITHOUT prepopulating test-only Provenance.CacheNamespace.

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
	if _, err := captureLLMComplete("anthropic-live", anthropicProf, req1, func() (*modelcall.Completion, error) {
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

	// Compare all pre-Turn-2 variants against the exact same Turn-1 committed boundary state
	// (prior boundary at h-1, index 1) using fresh adapter captures where only the tested dimension varies.
	simProf := promptcachesim.ResolveProfile(anthropicProf.PromptCache, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	probeCounter := promptcachesim.NewFixtureCounter("probe", func(s string) int { return max(1, len(s)/4) })

	// 1. Same-session positive control: run real adapter Prepare first (recording CredentialGeneration)
	// and verify it emits standing + bridge(h-1) + history = 3 markers.
	sameReq := req2
	sameReq.ControlCapture = &modelcall.RequestControlCapture{}
	wireSame := p.Prepare(sameReq, false)
	rawSame, err := json.Marshal(wireSame)
	if err != nil {
		t.Fatalf("marshal wireSame: %v", err)
	}
	parsedSame, err := promptcachesim.ParseAnthropicRequest(rawSame, simProf, probeCounter, promptcachesim.ParseOptions{})
	if err != nil {
		t.Fatalf("parse wireSame: %v", err)
	}
	if len(parsedSame.Markers) != 3 {
		t.Fatalf("pre-Turn-2 same-session positive control expected 3 markers (standing+bridge+history), got %d", len(parsedSame.Markers))
	}

	// 2. Peer-worker isolation (same AgentType "worker", distinct SessionID) on the exact same pre-Turn-2 state.
	peerReq := req2
	peerReq.Debug.SessionID = "sess-live-peer-worker-2"
	peerReq.ControlCapture = &modelcall.RequestControlCapture{}
	wirePeer := p.Prepare(peerReq, false)
	rawPeer, err := json.Marshal(wirePeer)
	if err != nil {
		t.Fatalf("marshal wirePeer: %v", err)
	}
	parsedPeer, err := promptcachesim.ParseAnthropicRequest(rawPeer, simProf, probeCounter, promptcachesim.ParseOptions{})
	if err != nil {
		t.Fatalf("parse wirePeer: %v", err)
	}
	if len(parsedPeer.Markers) != 2 {
		t.Fatalf("peer worker on same route must emit 2 markers (no inherited bridge), got %d", len(parsedPeer.Markers))
	}

	// 3. Credential rotation on the SAME providerID/model/profile isolates the boundary on the same pre-Turn-2 state.
	pRotated := anthropic.New("anthropic-live", srv.URL, "rotated-fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).WithPromptCache(anthropicProf.PromptCache)
	t.Cleanup(pRotated.CloseIdleConnections)
	reqRotated := req2
	reqRotated.ControlCapture = &modelcall.RequestControlCapture{}
	wireRotated := pRotated.Prepare(reqRotated, false)
	rawRotated, err := json.Marshal(wireRotated)
	if err != nil {
		t.Fatalf("marshal wireRotated: %v", err)
	}
	parsedRotated, err := promptcachesim.ParseAnthropicRequest(rawRotated, simProf, probeCounter, promptcachesim.ParseOptions{})
	if err != nil {
		t.Fatalf("parse wireRotated: %v", err)
	}
	if len(parsedRotated.Markers) != 2 {
		t.Fatalf("credential rotation on same providerID/model must not reuse prior bridge (want 2 markers, got %d)", len(parsedRotated.Markers))
	}

	// Now execute actual Turn 2 and verify boundary advancement separately.
	if _, err := captureLLMComplete("anthropic-live", anthropicProf, req2, func() (*modelcall.Completion, error) {
		return p.Complete(context.Background(), req2)
	}); err != nil {
		t.Fatalf("turn 2 Complete: %v", err)
	}
	// Replay of req2 after Turn 2 advanced the committed boundary to req2's end must emit 2 markers (no bridge).
	replayReq2 := req2
	replayReq2.ControlCapture = &modelcall.RequestControlCapture{}
	wireReplay2 := p.Prepare(replayReq2, false)
	rawReplay2, err := json.Marshal(wireReplay2)
	if err != nil {
		t.Fatalf("marshal wireReplay2: %v", err)
	}
	parsedReplay2, err := promptcachesim.ParseAnthropicRequest(rawReplay2, simProf, probeCounter, promptcachesim.ParseOptions{})
	if err != nil {
		t.Fatalf("parse wireReplay2: %v", err)
	}
	if len(parsedReplay2.Markers) != 2 {
		t.Fatalf("replay of req2 after Turn 2 advancement must emit 2 markers (no bridge when boundary coincides), got %d", len(parsedReplay2.Markers))
	}

	// 4. Real-clock TTL expiry probe using a short explicit history TTL on a dedicated session:
	// positive control via real adapter Prepare before TTL expiry emits 3 markers (bridge active),
	// then waiting past the TTL expires cleanly and emits 2 markers (no bridge).
	shortProf := providerprofile.Anthropic()
	shortProf.PromptCache = providerprofile.PromptCachePolicy{
		Profile: "anthropic",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(30 * time.Millisecond),
		},
	}
	pShort := anthropic.New("anthropic-short-ttl", srv.URL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).WithPromptCache(shortProf.PromptCache)
	t.Cleanup(pShort.CloseIdleConnections)
	shortReq1 := req1
	shortReq1.Debug.SessionID = "sess-live-short-ttl"
	shortReq1.ControlCapture = &modelcall.RequestControlCapture{}
	if _, err := captureLLMComplete("anthropic-short-ttl", shortProf, shortReq1, func() (*modelcall.Completion, error) {
		return pShort.Complete(context.Background(), shortReq1)
	}); err != nil {
		t.Fatalf("short-ttl turn 1 Complete: %v", err)
	}
	shortReq2 := req2
	shortReq2.Debug.SessionID = "sess-live-short-ttl"
	shortReq2.ControlCapture = &modelcall.RequestControlCapture{}
	shortSimProf := promptcachesim.ResolveProfile(shortProf.PromptCache, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	wirePreExp := pShort.Prepare(shortReq2, false)
	rawPreExp, err := json.Marshal(wirePreExp)
	if err != nil {
		t.Fatalf("marshal wirePreExp: %v", err)
	}
	parsedPreExp, err := promptcachesim.ParseAnthropicRequest(rawPreExp, shortSimProf, probeCounter, promptcachesim.ParseOptions{})
	if err != nil {
		t.Fatalf("parse wirePreExp: %v", err)
	}
	if len(parsedPreExp.Markers) != 3 {
		t.Fatalf("pre-expiry positive control expected 3 markers (standing+bridge+history), got %d", len(parsedPreExp.Markers))
	}
	time.Sleep(50 * time.Millisecond)
	shortReq2Exp := shortReq2
	shortReq2Exp.ControlCapture = &modelcall.RequestControlCapture{}
	wireExp := pShort.Prepare(shortReq2Exp, false)
	rawExp, err := json.Marshal(wireExp)
	if err != nil {
		t.Fatalf("marshal wireExp: %v", err)
	}
	parsedExp, err := promptcachesim.ParseAnthropicRequest(rawExp, shortSimProf, probeCounter, promptcachesim.ParseOptions{})
	if err != nil {
		t.Fatalf("parse wireExp: %v", err)
	}
	if len(parsedExp.Markers) != 2 {
		t.Fatalf("expired boundary must emit 2 markers (no bridge), got %d", len(parsedExp.Markers))
	}

	mu.Lock()
	if len(bodies) < 2 {
		mu.Unlock()
		t.Fatalf("expected at least 2 captured wire requests (Turn 1 + Turn 2), got %d", len(bodies))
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
	prof := promptcachesim.ResolveProfile(anthropicProf.PromptCache, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	counter := promptcachesim.NewFixtureCounter("pc07-live", func(s string) int { return max(1, len(s)/4) })

	parsed1, err := promptcachesim.ParseAnthropicRequest(body1, prof, counter, promptcachesim.ParseOptions{})
	if err != nil {
		t.Fatalf("parse body1: %v", err)
	}
	res1, err := sim.Simulate(promptcachesim.SimRequest{
		Profile:   prof,
		Namespace: promptcachesim.Namespace{RouteID: "anthropic-live", Model: "claude-sonnet-4-6"},
		Parsed:    parsed1,
		Counter:   counter,
	})
	if err != nil {
		t.Fatalf("simulate turn 1: %v", err)
	}
	if res1.Bins.TotalWrites() == 0 {
		t.Fatalf("turn 1 expected cache write, got %+v", res1.Bins)
	}

	clk.Advance(10 * time.Second)
	parsed2, err := promptcachesim.ParseAnthropicRequest(body2, prof, counter, promptcachesim.ParseOptions{})
	if err != nil {
		t.Fatalf("parse body2: %v", err)
	}
	if len(parsed2.Markers) < 3 {
		t.Fatalf("turn 2 expected standing + bridge + current history markers (>=3), got %d", len(parsed2.Markers))
	}
	res2, err := sim.Simulate(promptcachesim.SimRequest{
		Profile:   prof,
		Namespace: promptcachesim.Namespace{RouteID: "anthropic-live", Model: "claude-sonnet-4-6"},
		Parsed:    parsed2,
		Counter:   counter,
	})
	if err != nil {
		t.Fatalf("simulate turn 2: %v", err)
	}
	if res2.Bins.Read < res1.Bins.TotalWrites() {
		t.Fatalf("expected live bridge to read full Turn 1 prefix (%d tokens), got read=%d bins=%+v", res1.Bins.TotalWrites(), res2.Bins.Read, res2.Bins)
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
		if _, err := captureLLMComplete("anthropic-live", anthropicProf, reqP1, func() (*modelcall.Completion, error) {
			return p.Complete(context.Background(), reqP1)
		}); err != nil {
			t.Fatalf("parallel turn 1 Complete: %v", err)
		}
		reqP := reqP1
		reqP.Messages = msgsP
		reqP.ControlCapture = &modelcall.RequestControlCapture{}

		// Record turn 1 into simP first.
		resP1, err := simP.Simulate(promptcachesim.SimRequest{
			Profile:   prof,
			Namespace: promptcachesim.Namespace{RouteID: "anthropic-live", Model: "claude-sonnet-4-6"},
			Parsed:    parsed1,
			Counter:   counter,
		})
		if err != nil {
			t.Fatalf("simulate parallel turn 1: %v", err)
		}
		clkP.Advance(5 * time.Second)

		// Prepare reqP through real Anthropic adapter: because 30 parallel tool results collapse,
		// ProjectPromptCacheForRoute must NOT spend a bridge slot, yet simP must still READ Turn 1's full prefix!
		reqP.ControlCapture = reqP1.ControlCapture
		projP := providerwire.ProjectPromptCacheForRoute("anthropic-live", reqP, anthropicProf.PromptCache, modelinfo.ModelCapabilities{})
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
		resP2, err := simP.Simulate(promptcachesim.SimRequest{
			Profile:   prof,
			Namespace: promptcachesim.Namespace{RouteID: "anthropic-live", Model: "claude-sonnet-4-6"},
			Parsed:    parsedP,
			Counter:   counter,
		})
		if err != nil {
			t.Fatalf("simulate parallel turn 2: %v", err)
		}
		if resP2.Bins.Read < resP1.Bins.TotalWrites() {
			t.Fatalf("30 parallel tool calls expected full Turn 1 cache read (%d), got read=%d bins=%+v", resP1.Bins.TotalWrites(), resP2.Bins.Read, resP2.Bins)
		}
	})

	t.Run("captureLLMStream terminal path seeds boundary on success and skips on error", func(t *testing.T) {
		reqStream := req1
		reqStream.Debug.SessionID = "sess-stream-bridge"
		ccStream := &modelcall.RequestControlCapture{}
		ccStream.RecordEmittedHistoryBoundary(1, "h-1", 1)
		reqStream.ControlCapture = ccStream

		// Failed stream must NOT seed boundary.
		chFail, err := captureLLMStream(context.Background(), "anthropic-live", anthropicProf, reqStream, func() (<-chan modelcall.StreamChunk, error) {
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
		if proj := providerwire.ProjectPromptCacheForRoute("anthropic-live", reqNext, anthropicProf.PromptCache, modelinfo.ModelCapabilities{}); proj.BridgeIndex != -1 {
			t.Fatalf("failed stream must not seed prior boundary, got %+v", proj)
		}

		// Successful stream terminal path MUST seed boundary for next send.
		chOK, err := captureLLMStream(context.Background(), "anthropic-live", anthropicProf, reqStream, func() (<-chan modelcall.StreamChunk, error) {
			ch := make(chan modelcall.StreamChunk, 2)
			ch <- modelcall.StreamChunk{Content: "done", Usage: modelcall.TokenUsage{PromptTokens: 7000, CacheCreationInputTokens: 7000, Present: true}}
			close(ch)
			return ch, nil
		})
		if err != nil {
			t.Fatalf("captureLLMStream ok open: %v", err)
		}
		for range chOK {
		}
		projOK := providerwire.ProjectPromptCacheForRoute("anthropic-live", reqNext, anthropicProf.PromptCache, modelinfo.ModelCapabilities{})
		if projOK.BridgeConstraint != providerwire.BridgeApplied || projOK.BridgeIndex != 1 {
			t.Fatalf("successful stream terminal path must seed bridge at 1, got %+v", projOK)
		}
	})
}
