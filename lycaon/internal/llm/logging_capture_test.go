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
	"slices"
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

func dualTTLAnthropicProfile() providerprofile.Profile {
	prof := providerprofile.Anthropic()
	prof.PromptCache = providerprofile.PromptCachePolicy{
		Profile: "anthropic",
		Mode:    providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
		Bridge: providerprofile.PromptCacheBridge{
			MaxSlots: 4, Lookback: 20, CollapseToolRuns: true,
			MinPrefixTokens: providerprofile.PrefixMinimum{Tokens: 2048},
		},
	}
	return prof
}

func parsePreparedAnthropicWire(t *testing.T, p *anthropic.Provider, req modelcall.CompletionRequest, simProf promptcachesim.ResolvedProfile, counter promptcachesim.UnitCounter) *promptcachesim.ParsedRequest {
	t.Helper()
	req.ControlCapture = &modelcall.RequestControlCapture{}
	raw, err := json.Marshal(p.Prepare(req, false))
	if err != nil {
		t.Fatalf("marshal prepared anthropic request: %v", err)
	}
	parsed, err := promptcachesim.ParseAnthropicRequest(raw, simProf, counter, promptcachesim.ParseOptions{})
	if err != nil {
		t.Fatalf("parse prepared anthropic request: %v", err)
	}
	return parsed
}

func TestAnthropicLiveUnseededSecondSendAndSimulatorReadWriteBins(t *testing.T) {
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
			"id":"msg_live_two_turn",
			"type":"message",
			"role":"assistant",
			"model":"claude-sonnet-4-6",
			"content":[{"type":"text","text":"ok"}],
			"stop_reason":"end_turn",
			"usage":{"input_tokens":0,"output_tokens":12,"cache_creation_input_tokens":7000,"cache_read_input_tokens":0}
		}`))
	}))
	defer srv.Close()

	anthropicProf := dualTTLAnthropicProfile()
	p := anthropic.New("anthropic-live", srv.URL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).WithPromptCache(anthropicProf.PromptCache)
	t.Cleanup(p.CloseIdleConnections)

	thinkOff := false
	standingText := strings.Repeat("standing policy section for prompt cache minimum threshold. ", 260)
	historyText := strings.Repeat("initial fitted history context for bridge lookup verification. ", 120)

	req1 := modelcall.CompletionRequest{
		Model:            "claude-sonnet-4-6",
		ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
		ControlCapture:   &modelcall.RequestControlCapture{},
		Debug:            modelcall.RequestDebug{SessionID: "sess-live-bridge", AgentType: "worker", Purpose: "turn"},
		Messages: []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "opening", Role: api.MessageRoleUser, Content: "Investigate project changes."},
			{ID: "assessment", Role: api.MessageRoleAssistant, Content: "The project changes are ready for review."},
			{ID: "h-1", Role: api.MessageRoleUser, Content: historyText, PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
	}
	msgs2 := continuedHistory(req1)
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

	simProf := promptcachesim.ResolveProfile(anthropicProf.PromptCache, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	probeCounter := promptcachesim.NewFixtureCounter("probe", func(s string) int { return max(1, len(s)/4) })

	fresh := parsePreparedAnthropicWire(t, p, req2, simProf, probeCounter)
	prior := parsePreparedAnthropicWire(t, p, req1, simProf, probeCounter)
	if _, err := captureLLMComplete("anthropic-live", anthropicProf, req1, func() (*modelcall.Completion, error) {
		return p.Complete(context.Background(), req1)
	}); err != nil {
		t.Fatalf("turn 1 Complete: %v", err)
	}

	verifyPreTurn2Isolation(t, srv.URL, anthropicProf, p, req2, simProf, probeCounter, prior, fresh)
	if _, err := captureLLMComplete("anthropic-live", anthropicProf, req2, func() (*modelcall.Completion, error) {
		return p.Complete(context.Background(), req2)
	}); err != nil {
		t.Fatalf("turn 2 Complete: %v", err)
	}
	assertBridgePlacement(t, prior, fresh, parsePreparedAnthropicWire(t, p, req2, simProf, probeCounter), false)

	verifySynctestTTLExpiry(t, anthropicProf, req1, req2, simProf, probeCounter, prior, fresh)

	mu.Lock()
	if len(bodies) < 2 {
		n := len(bodies)
		mu.Unlock()
		t.Fatalf("expected at least 2 captured wire requests (Turn 1 + Turn 2), got %d", n)
	}
	body1, body2 := bodies[0], bodies[1]
	mu.Unlock()

	parsed1, prof, counter := verifySimulatedTwoTurnReadWrite(t, anthropicProf, body1, body2, fresh)

	t.Run("30 parallel tool calls hit without bridge via collapsed position distance", func(t *testing.T) {
		verifyParallelToolsCollapseWithoutBridge(t, anthropicProf, p, req1, parsed1, prof, counter)
	})
	t.Run("captureLLMStream terminal path seeds boundary on success and skips on error", func(t *testing.T) {
		verifyStreamBoundarySeeding(t, anthropicProf, req1, req2)
	})
}

func continuedHistory(req modelcall.CompletionRequest) []api.Message {
	rows := slices.Clone(req.Messages)
	rows[len(rows)-1].PromptCacheBreakpoint = ""
	return rows
}

// Compare the emitted checkpoints with the same send prepared before any write.
func assertBridgePlacement(t *testing.T, prior, fresh, got *promptcachesim.ParsedRequest, bridged bool) {
	t.Helper()
	boundary := len(prior.Positions) - 1
	if boundary <= 1 || boundary >= len(fresh.Positions)-1 || len(got.Positions) != len(fresh.Positions) {
		t.Fatal("missing distinct opening, prior and current history positions")
	}
	previous := prior.Positions[boundary]
	if previous.Marker == nil || previous.Marker.TTL != 5*time.Minute || fresh.Positions[boundary].Marker != nil || fresh.Positions[boundary].ContentHash != previous.ContentHash {
		t.Fatal("prior history boundary is not isolated from fresh placement")
	}
	for i, ttl := range map[int]time.Duration{0: time.Hour, 1: 5 * time.Minute, len(fresh.Positions) - 1: 5 * time.Minute} {
		if m := fresh.Positions[i].Marker; m == nil || m.TTL != ttl {
			t.Fatalf("fresh marker at %d = %+v, want lifetime %v", i, m, ttl)
		}
	}
	var want []promptcachesim.WireMarker
	for i, pos := range fresh.Positions {
		if got.Positions[i].ContentHash != pos.ContentHash {
			t.Fatalf("wire prefix changed at %d", i)
		}
		if bridged && i == boundary {
			want = append(want, *previous.Marker)
		} else if pos.Marker != nil {
			want = append(want, *pos.Marker)
		}
	}
	if len(got.Violations) > 0 || !slices.Equal(got.Markers, want) {
		t.Fatalf("bridge=%v checkpoints=%+v want %+v violations=%+v", bridged, got.Markers, want, got.Violations)
	}
}

func verifyPreTurn2Isolation(t *testing.T, srvURL string, anthropicProf providerprofile.Profile, p *anthropic.Provider, req2 modelcall.CompletionRequest, simProf promptcachesim.ResolvedProfile, counter promptcachesim.UnitCounter, prior, fresh *promptcachesim.ParsedRequest) {
	t.Helper()
	assertBridgePlacement(t, prior, fresh, parsePreparedAnthropicWire(t, p, req2, simProf, counter), true)
	peerReq := req2
	peerReq.Debug.SessionID = "sess-live-peer-worker-2"
	assertBridgePlacement(t, prior, fresh, parsePreparedAnthropicWire(t, p, peerReq, simProf, counter), false)
	pRotated := anthropic.New("anthropic-live", srvURL, "rotated-fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).WithPromptCache(anthropicProf.PromptCache)
	t.Cleanup(pRotated.CloseIdleConnections)
	assertBridgePlacement(t, prior, fresh, parsePreparedAnthropicWire(t, pRotated, req2, simProf, counter), false)
}

func verifySynctestTTLExpiry(t *testing.T, anthropicProf providerprofile.Profile, req1, req2 modelcall.CompletionRequest, simProf promptcachesim.ResolvedProfile, counter promptcachesim.UnitCounter, prior, fresh *promptcachesim.ParsedRequest) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		pExp := anthropic.New("anthropic-synctest-ttl", "https://example.invalid", "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).WithPromptCache(anthropicProf.PromptCache)
		t.Cleanup(pExp.CloseIdleConnections)
		expReq1 := req1
		expReq1.Debug.SessionID = "sess-live-synctest-ttl"
		expReq1.ControlCapture = &modelcall.RequestControlCapture{}
		_ = pExp.Prepare(expReq1, false)
		if _, err := captureLLMComplete("anthropic-synctest-ttl", anthropicProf, expReq1, func() (*modelcall.Completion, error) {
			return &modelcall.Completion{
				Content: "ok",
				Usage:   modelcall.TokenUsage{PromptTokens: 7000, CacheCreationInputTokens: 7000, Present: true},
			}, nil
		}); err != nil {
			t.Fatalf("synctest turn 1 captureLLMComplete: %v", err)
		}
		expReq2 := req2
		expReq2.Debug.SessionID = "sess-live-synctest-ttl"
		assertBridgePlacement(t, prior, fresh, parsePreparedAnthropicWire(t, pExp, expReq2, simProf, counter), true)
		time.Sleep(anthropicProf.PromptCache.Lifetime.History.Duration() + time.Nanosecond)
		assertBridgePlacement(t, prior, fresh, parsePreparedAnthropicWire(t, pExp, expReq2, simProf, counter), false)
	})
}

func verifySimulatedTwoTurnReadWrite(t *testing.T, anthropicProf providerprofile.Profile, body1, body2 []byte, fresh *promptcachesim.ParsedRequest) (*promptcachesim.ParsedRequest, promptcachesim.ResolvedProfile, promptcachesim.UnitCounter) {
	t.Helper()
	clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))
	sim := promptcachesim.NewSimulator(clk)
	prof := promptcachesim.ResolveProfile(anthropicProf.PromptCache, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	counter := promptcachesim.NewFixtureCounter("live-two-turn", func(s string) int { return max(1, len(s)/4) })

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
	assertBridgePlacement(t, parsed1, fresh, parsed2, true)
	res2, err := sim.Simulate(promptcachesim.SimRequest{
		Profile:   prof,
		Namespace: promptcachesim.Namespace{RouteID: "anthropic-live", Model: "claude-sonnet-4-6"},
		Parsed:    parsed2,
		Counter:   counter,
	})
	if err != nil {
		t.Fatalf("simulate turn 2: %v", err)
	}
	if res2.Bins.Read != parsed1.TotalTokens || res2.Bins.Read != res1.Bins.TotalWrites() {
		t.Fatalf("expected live bridge to read full Turn 1 prefix (%d tokens), got read=%d bins=%+v", res1.Bins.TotalWrites(), res2.Bins.Read, res2.Bins)
	}
	return parsed1, prof, counter
}

func verifyParallelToolsCollapseWithoutBridge(t *testing.T, anthropicProf providerprofile.Profile, p *anthropic.Provider, req1 modelcall.CompletionRequest, parsed1 *promptcachesim.ParsedRequest, prof promptcachesim.ResolvedProfile, counter promptcachesim.UnitCounter) {
	t.Helper()
	clkP := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 9, 5, 0, 0, time.UTC))
	simP := promptcachesim.NewSimulator(clkP)
	parallelCalls := make([]api.ToolCall, 30)
	for i := range 30 {
		parallelCalls[i] = api.ToolCall{ID: fmt.Sprintf("call_%d", i), Name: "read", Args: map[string]any{"path": fmt.Sprintf("f%d.go", i)}}
	}
	msgsP := append(continuedHistory(req1), api.Message{ID: "a-batch", Role: api.MessageRoleAssistant, Content: "batch", ToolCalls: parallelCalls})
	for i := range 30 {
		msgsP = append(msgsP, api.Message{
			ID:         fmt.Sprintf("tr-%d", i),
			Role:       api.MessageRoleTool,
			ToolResult: &api.ToolResult{Tool: "read", ToolCallID: fmt.Sprintf("call_%d", i), Content: fmt.Sprintf("res %d", i)},
		})
	}
	msgsP[len(msgsP)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory

	reqP1 := req1
	reqP1.Debug.SessionID = "sess-parallel-30"
	reqP1.ControlCapture = &modelcall.RequestControlCapture{}
	if _, err := captureLLMComplete("anthropic-live", anthropicProf, reqP1, func() (*modelcall.Completion, error) {
		return p.Complete(context.Background(), reqP1)
	}); err != nil {
		t.Fatalf("parallel turn 1 Complete: %v", err)
	}
	resP1, err := simP.Simulate(promptcachesim.SimRequest{
		Profile: prof, Namespace: promptcachesim.Namespace{RouteID: "anthropic-live", Model: "claude-sonnet-4-6"}, Parsed: parsed1, Counter: counter,
	})
	if err != nil {
		t.Fatalf("simulate parallel turn 1: %v", err)
	}
	clkP.Advance(5 * time.Second)

	reqP := reqP1
	reqP.Messages = msgsP
	reqP.ControlCapture = reqP1.ControlCapture
	projP := providerwire.ProjectPromptCacheForRoute("anthropic-live", reqP, anthropicProf.PromptCache, modelinfo.ModelCapabilities{})
	if projP.BridgeConstraint != providerwire.BridgeWithinLookback || projP.BridgeIndex != -1 {
		t.Fatalf("30 parallel tool calls must stay within lookback without bridge, got %+v", projP)
	}
	parsedP := parsePreparedAnthropicWire(t, p, reqP, prof, counter)
	resP2, err := simP.Simulate(promptcachesim.SimRequest{
		Profile: prof, Namespace: promptcachesim.Namespace{RouteID: "anthropic-live", Model: "claude-sonnet-4-6"}, Parsed: parsedP, Counter: counter,
	})
	if err != nil {
		t.Fatalf("simulate parallel turn 2: %v", err)
	}
	if resP2.Bins.Read < resP1.Bins.TotalWrites() {
		t.Fatalf("30 parallel tool calls expected full Turn 1 cache read (%d), got read=%d bins=%+v", resP1.Bins.TotalWrites(), resP2.Bins.Read, resP2.Bins)
	}
}

func verifyStreamBoundarySeeding(t *testing.T, anthropicProf providerprofile.Profile, req1, req2 modelcall.CompletionRequest) {
	t.Helper()
	reqStream := req1
	reqStream.Debug.SessionID = "sess-stream-bridge"
	ccStream := &modelcall.RequestControlCapture{}
	boundary, id, count, ok := req1.ControlCapture.LastEmittedHistoryBoundary()
	if !ok || boundary != len(req1.Messages)-1 || req1.Messages[boundary].ID != id {
		t.Fatal("missing initial history checkpoint")
	}
	ccStream.RecordEmittedHistoryBoundary(boundary, id, count)
	reqStream.ControlCapture = ccStream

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
	if projOK.BridgeConstraint != providerwire.BridgeApplied || projOK.BridgeIndex != boundary {
		t.Fatalf("successful stream terminal path must seed bridge at %d, got %+v", boundary, projOK)
	}
}

type simLoopbackCapture struct {
	mu       sync.Mutex
	bodies   [][]byte
	simRes   []*promptcachesim.SimResult
	parsedRq []*promptcachesim.ParsedRequest
}

func newSimLoopbackServer(providerID, modelID string, simProf promptcachesim.ResolvedProfile, counter promptcachesim.UnitCounter) (*httptest.Server, *simLoopbackCapture) {
	clk := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC))
	sim := promptcachesim.NewSimulator(clk)
	capRec := &simLoopbackCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		parsed, err := promptcachesim.ParseAnthropicRequest(body, simProf, counter, promptcachesim.ParseOptions{})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		capRec.mu.Lock()
		if len(capRec.bodies) > 0 {
			clk.Advance(5 * time.Second)
		}
		res, simErr := sim.Simulate(promptcachesim.SimRequest{
			Profile:   simProf,
			Namespace: promptcachesim.Namespace{RouteID: providerID, Model: modelID},
			Parsed:    parsed,
			Counter:   counter,
		})
		capRec.bodies = append(capRec.bodies, body)
		capRec.parsedRq = append(capRec.parsedRq, parsed)
		capRec.simRes = append(capRec.simRes, res)
		seq := len(capRec.bodies)
		capRec.mu.Unlock()
		if simErr != nil {
			http.Error(w, simErr.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          fmt.Sprintf("msg_%d", seq),
			"type":        "message",
			"role":        "assistant",
			"model":       modelID,
			"stop_reason": "end_turn",
			"content":     []map[string]any{{"type": "text", "text": "ok"}},
			"usage": map[string]any{
				"input_tokens":                res.Bins.Uncached,
				"cache_read_input_tokens":     res.Bins.Read,
				"cache_creation_input_tokens": res.Bins.TotalWrites(),
				"cache_creation": map[string]any{
					"ephemeral_1h_input_tokens": res.Bins.WriteByTTL[time.Hour],
					"ephemeral_5m_input_tokens": res.Bins.WriteByTTL[5*time.Minute],
				},
				"output_tokens": 12,
			},
		})
	}))
	return srv, capRec
}

func buildSevenExchangeMessages(standingText, historyText string) []api.Message {
	msgs := []api.Message{
		{ID: "sys", Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
		{ID: "h-1", Role: api.MessageRoleUser, Content: historyText},
	}
	for ex := range 7 {
		msgs = append(msgs,
			api.Message{
				ID:        fmt.Sprintf("a-%d", ex),
				Role:      api.MessageRoleAssistant,
				Content:   fmt.Sprintf("step %d explanation", ex),
				ToolCalls: []api.ToolCall{{ID: fmt.Sprintf("call-%d", ex), Name: "read", Args: map[string]any{"path": fmt.Sprintf("file_%d.go", ex)}}},
			},
			api.Message{
				ID:         fmt.Sprintf("tr-%d", ex),
				Role:       api.MessageRoleTool,
				ToolResult: &api.ToolResult{Tool: "read", ToolCallID: fmt.Sprintf("call-%d", ex), Content: fmt.Sprintf("contents %d", ex)},
			},
		)
	}
	msgs[len(msgs)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
	return msgs
}

func assertSevenExchangeTurn2(t *testing.T, body2 []byte, parsed1, parsed2 *promptcachesim.ParsedRequest, res2 *promptcachesim.SimResult) {
	t.Helper()
	var wire2 struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type         string `json:"type"`
				CacheControl *struct {
					Type string `json:"type"`
					TTL  string `json:"ttl"`
				} `json:"cache_control"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body2, &wire2); err != nil {
		t.Fatalf("unmarshal wire2: %v", err)
	}
	if len(wire2.Messages) == 0 || len(wire2.Messages[0].Content) == 0 || wire2.Messages[0].Content[0].CacheControl == nil || wire2.Messages[0].Content[0].CacheControl.TTL != "5m" {
		gotTTL := ""
		if len(wire2.Messages) > 0 && len(wire2.Messages[0].Content) > 0 && wire2.Messages[0].Content[0].CacheControl != nil {
			gotTTL = wire2.Messages[0].Content[0].CacheControl.TTL
		}
		t.Fatalf("expected surviving old bridge marker (5m) on h-1 (messages[0].content[0]), got wireMessages=%d firstBlockTTL=%q parsedMarkers=%d",
			len(wire2.Messages), gotTTL, len(parsed2.Markers))
	}
	if len(parsed2.Markers) != 3 || parsed2.Markers[0].TTL != time.Hour || parsed2.Markers[1].TTL != 5*time.Minute || parsed2.Markers[2].TTL != 5*time.Minute {
		t.Fatalf("expected 3 markers on Turn 2 (1h standing + 5m surviving bridge + 5m current history), got count=%d", len(parsed2.Markers))
	}
	wantRead := parsed1.TotalTokens
	wantWrite := parsed2.TotalTokens - parsed1.TotalTokens
	if res2.Bins.Read != wantRead {
		t.Fatalf("turn 2 expected full Turn 1 prefix read=%d, got read=%d write=%d uncached=%d",
			wantRead, res2.Bins.Read, res2.Bins.TotalWrites(), res2.Bins.Uncached)
	}
	if res2.Bins.TotalWrites() != wantWrite || res2.Bins.WriteByTTL[5*time.Minute] != wantWrite || res2.Bins.Uncached != 0 {
		t.Fatalf("turn 2 expected exact incremental 5m write=%d and uncached=0, got read=%d write1h=%d write5m=%d uncached=%d",
			wantWrite, res2.Bins.Read, res2.Bins.WriteByTTL[time.Hour], res2.Bins.WriteByTTL[5*time.Minute], res2.Bins.Uncached)
	}
}

func TestAnthropicSevenExchangeMultiBlockTwoDispatchLoopback(t *testing.T) {
	providerwire.ClearCommittedHistoryBoundaries()
	t.Cleanup(providerwire.ClearCommittedHistoryBoundaries)

	const (
		providerID = "anthropic-7ex-loopback"
		modelID    = "claude-sonnet-4-6"
	)
	anthropicProf := dualTTLAnthropicProfile()
	simProf := promptcachesim.ResolveProfile(anthropicProf.PromptCache, promptcachesim.GrammarAnthropicMessages, modelID)
	counter := promptcachesim.NewFixtureCounter("seven-exchange", func(s string) int { return max(1, len(s)/4) })

	srv, capRec := newSimLoopbackServer(providerID, modelID, simProf, counter)
	defer srv.Close()

	p := anthropic.New(providerID, srv.URL, "fixture-key", []modelinfo.Entry{{ID: modelID}}).WithPromptCache(anthropicProf.PromptCache)
	defer p.CloseIdleConnections()

	standingText := strings.Repeat("standing system prompt ", 600)
	historyText := strings.Repeat("prior user checkpoint ", 500)
	thinkOff := false

	req1 := modelcall.CompletionRequest{
		Model:            modelID,
		ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
		ControlCapture:   &modelcall.RequestControlCapture{},
		Debug:            modelcall.RequestDebug{SessionID: "sess-7ex", AgentType: "worker", Purpose: "turn"},
		Messages: []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "h-1", Role: api.MessageRoleUser, Content: historyText, PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
	}
	if _, err := captureLLMComplete(providerID, anthropicProf, req1, func() (*modelcall.Completion, error) {
		return p.Complete(context.Background(), req1)
	}); err != nil {
		t.Fatalf("turn 1 Complete: %v", err)
	}

	capRec.mu.Lock()
	parsed1, res1 := capRec.parsedRq[0], capRec.simRes[0]
	capRec.mu.Unlock()
	if len(parsed1.Markers) != 2 || parsed1.Markers[0].TTL != time.Hour || parsed1.Markers[1].TTL != 5*time.Minute {
		t.Fatalf("turn 1 markers = %d (want 2 with 1h standing + 5m history)", len(parsed1.Markers))
	}
	if res1.Bins.WriteByTTL[time.Hour] <= 0 || res1.Bins.WriteByTTL[5*time.Minute] <= 0 || res1.Bins.TotalWrites() != parsed1.TotalTokens || res1.Bins.Uncached != 0 {
		t.Fatalf("turn 1 expected 1h+5m writes totaling %d with uncached=0, got read=%d write1h=%d write5m=%d uncached=%d",
			parsed1.TotalTokens, res1.Bins.Read, res1.Bins.WriteByTTL[time.Hour], res1.Bins.WriteByTTL[5*time.Minute], res1.Bins.Uncached)
	}

	req2 := req1
	req2.Messages = buildSevenExchangeMessages(standingText, historyText)
	req2.ControlCapture = &modelcall.RequestControlCapture{}
	if _, err := captureLLMComplete(providerID, anthropicProf, req2, func() (*modelcall.Completion, error) {
		return p.Complete(context.Background(), req2)
	}); err != nil {
		t.Fatalf("turn 2 Complete: %v", err)
	}

	capRec.mu.Lock()
	if len(capRec.bodies) != 2 {
		nBodies := len(capRec.bodies)
		capRec.mu.Unlock()
		t.Fatalf("expected 2 loopback dispatches, got %d", nBodies)
	}
	body2, parsed2, res2 := capRec.bodies[1], capRec.parsedRq[1], capRec.simRes[1]
	capRec.mu.Unlock()
	assertSevenExchangeTurn2(t, body2, parsed1, parsed2, res2)

	t.Run("disabled policy control emits zero breakpoints", func(t *testing.T) {
		pDisabled := anthropic.New("anthropic-7ex-disabled", srv.URL, "fixture-key", []modelinfo.Entry{{ID: modelID}})
		defer pDisabled.CloseIdleConnections()
		parsedDisabled := parsePreparedAnthropicWire(t, pDisabled, req1, simProf, counter)
		if len(parsedDisabled.Markers) != 0 || parsedDisabled.TopLevelMarker != nil {
			t.Fatalf("disabled policy must emit zero markers, got markers=%d topLevel=%v", len(parsedDisabled.Markers), parsedDisabled.TopLevelMarker != nil)
		}
	})
}

func TestCaptureLLMStreamLogsZeroReportedUsage(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "stream-zero-usage.jsonl")
	t.Setenv("LYCAON_LLM_DEBUG", "1")
	t.Setenv("LYCAON_LLM_DEBUG_FILE", logPath)
	observability.CloseLLMDebug()
	t.Cleanup(observability.CloseLLMDebug)

	req := modelcall.CompletionRequest{
		Model:    "mock",
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
	}
	ch, err := captureLLMStream(t.Context(), "mock", providerprofile.Default(), req, func() (<-chan modelcall.StreamChunk, error) {
		inner := make(chan modelcall.StreamChunk, 2)
		inner <- modelcall.StreamChunk{Content: "ok"}
		inner <- modelcall.StreamChunk{Usage: modelcall.TokenUsage{Present: true}, Done: true}
		close(inner)
		return inner, nil
	})
	testutil.FailErr(t, "captureLLMStream reported zero usage", err)
	for range ch {
	}

	var data []byte
	testutil.WaitFor(t, "zero-usage stream capture is written", func() bool {
		var readErr error
		data, readErr = os.ReadFile(logPath)
		return readErr == nil && len(data) > 0
	})
	var entry struct {
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	testutil.FailErr(t, "unmarshal stream capture", json.Unmarshal(data[:len(data)-1], &entry))
	if entry.Usage == nil {
		t.Fatal("stream with reported zero usage omitted usage from capture")
	}
	if entry.Usage.PromptTokens != 0 || entry.Usage.CompletionTokens != 0 {
		t.Fatalf("usage = %+v, want zero counts", entry.Usage)
	}
}
