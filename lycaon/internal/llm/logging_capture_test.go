package llm

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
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
