package openaicompat

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEncodeChatCompletionRequestTemperature(t *testing.T) {
	zero := 0.0
	nonzero := 0.7

	thinkingOff := false
	thinkingOn := true
	thinkingModes := []struct {
		name       string
		thinkingOn bool
		override   *modelcall.ThinkingOverride
	}{
		{name: "thinking_off", thinkingOn: false, override: &modelcall.ThinkingOverride{Mode: api.ThinkingModeFixed, Enabled: &thinkingOff}},
		{name: "thinking_on", thinkingOn: true, override: &modelcall.ThinkingOverride{Mode: api.ThinkingModeFixed, Enabled: &thinkingOn, Effort: "medium"}},
	}

	for _, tm := range thinkingModes {
		t.Run(tm.name, func(t *testing.T) {
			cases := []struct {
				name    string
				temp    *float64
				wantKey bool
				wantVal float64
			}{
				{name: "missing", temp: nil, wantKey: false},
				{name: "zero", temp: &zero, wantKey: true, wantVal: 0},
				{name: "nonzero", temp: &nonzero, wantKey: true, wantVal: 0.7},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					p := New("temp-test", "http://127.0.0.1:1", "", []modelinfo.Entry{{
						ID:          "test-model",
						Temperature: tc.temp,
						Thinking: &modelinfo.ThinkingCapabilities{
							State:      api.ThinkingCapabilityStateSupported,
							Efforts:    []string{"low", "medium", "high"},
							CanEnable:  true,
							CanDisable: true,
						},
					}})
					req := modelcall.CompletionRequest{
						Model:            "test-model",
						Messages:         []api.Message{{Role: api.MessageRoleUser, Content: "hi"}},
						ThinkingOverride: tm.override,
					}
					body, err := encodeChatCompletionRequest(req, p, false, controlOpts{})
					if err != nil {
						t.Fatalf("encode request: %v", err)
					}
					var raw map[string]any
					if err := json.Unmarshal(body, &raw); err != nil {
						t.Fatalf("unmarshal body: %v", err)
					}
					wantKey := tc.wantKey && !tm.thinkingOn
					got, present := raw["temperature"]
					if present != wantKey {
						t.Fatalf("temperature present = %v (val=%v), want %v; body=%s", present, got, wantKey, body)
					}
					if wantKey {
						num, ok := got.(float64)
						if !ok || (num-tc.wantVal) > 1e-5 || (tc.wantVal-num) > 1e-5 {
							t.Fatalf("temperature = %v, want %v", got, tc.wantVal)
						}
					}
				})
			}
		})
	}
}

func TestStreamReasoningDetailsOutOfOrderNoDuplication(t *testing.T) {
	p := New("stream-test", "http://127.0.0.1:1", "", []modelinfo.Entry{{ID: "test-model"}})
	orders := []struct {
		name         string
		chunks       []string
		wantStreamed string
		wantFinal    string
	}{
		{
			name: "in_order",
			chunks: []string{
				`data: {"choices":[{"delta":{"reasoning_details":[{"index":0,"type":"reasoning.text","text":"alpha "}]}}]}`,
				`data: {"choices":[{"delta":{"reasoning_details":[{"index":1,"type":"reasoning.text","text":"beta"}]}}]}`,
				`data: {"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			},
			wantStreamed: "alpha beta",
			wantFinal:    "alpha beta",
		},
		{
			name: "reverse_order",
			chunks: []string{
				`data: {"choices":[{"delta":{"reasoning_details":[{"index":1,"type":"reasoning.text","text":"beta"}]}}]}`,
				`data: {"choices":[{"delta":{"reasoning_details":[{"index":0,"type":"reasoning.text","text":"alpha "}]}}]}`,
				`data: {"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			},
			wantStreamed: "betaalpha ",
			wantFinal:    "alpha beta",
		},
		{
			name: "interleaved_growth",
			chunks: []string{
				`data: {"choices":[{"delta":{"reasoning_details":[{"index":1,"type":"reasoning.text","text":"b1"}]}}]}`,
				`data: {"choices":[{"delta":{"reasoning_details":[{"index":0,"type":"reasoning.text","text":"a1"}]}}]}`,
				`data: {"choices":[{"delta":{"reasoning_details":[{"index":1,"type":"reasoning.text","text":"b2"}]}}]}`,
				`data: {"choices":[{"delta":{"reasoning_details":[{"index":0,"type":"reasoning.text","text":"a2"}]}}]}`,
				`data: {"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			},
			wantStreamed: "b1a1b2a2",
			wantFinal:    "a1a2b1b2",
		},
	}

	for _, tc := range orders {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(strings.Join(tc.chunks, "\n\n") + "\n\n")),
			}
			ch, err := p.streamChatCompletionFromResponse(t.Context(), modelcall.CompletionRequest{Model: "test-model"}, resp)
			if err != nil {
				t.Fatalf("open stream: %v", err)
			}
			var streamed strings.Builder
			var finalDetails []json.RawMessage
			for chunk := range ch {
				if chunk.Err != nil {
					t.Fatalf("unexpected chunk error: %v", chunk.Err)
				}
				streamed.WriteString(chunk.Reasoning)
				if chunk.Done {
					finalDetails = chunk.ReasoningDetails
				}
			}
			var finalText strings.Builder
			for _, raw := range finalDetails {
				var d reasoningDetailDelta
				if err := json.Unmarshal(raw, &d); err != nil {
					t.Fatalf("unmarshal detail: %v", err)
				}
				finalText.WriteString(d.Text)
				finalText.WriteString(d.Summary)
			}
			if finalText.String() != tc.wantFinal {
				t.Fatalf("final reasoning = %q, want %q", finalText.String(), tc.wantFinal)
			}
			if streamed.String() != tc.wantStreamed {
				t.Fatalf("streamed reasoning = %q, want %q (arrival order)", streamed.String(), tc.wantStreamed)
			}
		})
	}
}

func TestReasoningFallbackCachedForDefaultModel(t *testing.T) {
	reasoningUnsupported.Clear()
	defer reasoningUnsupported.Clear()

	var attempts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "reasoning_effort") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Unsupported parameter: reasoning_effort","type":"invalid_request_error","param":"reasoning_effort","code":"unsupported_parameter"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"gen-1","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	p := New("default-model-cache-test", srv.URL, "", []modelinfo.Entry{{
		ID:              "default-thinking-model",
		ReasoningEffort: "medium",
		Thinking: &modelinfo.ThinkingCapabilities{
			State:      api.ThinkingCapabilityStateSupported,
			Efforts:    []string{"low", "medium", "high"},
			CanEnable:  true,
			CanDisable: true,
		},
	}})

	req := modelcall.CompletionRequest{
		// Model intentionally empty to exercise default model resolution.
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
	}
	if _, err := p.Complete(t.Context(), req); err != nil {
		t.Fatalf("first complete: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("first complete attempts = %d, want 2 (reject + fallback)", attempts)
	}
	if _, err := p.Complete(t.Context(), req); err != nil {
		t.Fatalf("second complete: %v", err)
	}
	if attempts != 3 {
		t.Fatalf("second complete attempts = %d, want 3 (cached fallback without retry)", attempts)
	}
}

func TestWireProvenanceOmitsNonCallableTools(t *testing.T) {
	prof := providerprofile.OpenAI()
	prof.OmitToolsWhenNotCallable = true
	p := New("prov-test", "http://127.0.0.1:1", "", []modelinfo.Entry{{ID: "test-model"}}).WithProfile(prof)

	req := &modelcall.CompletionRequest{
		Model:    "test-model",
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}},
		Tools:    []tools.ToolMeta{{Name: "read_file", Description: "read"}},
		ToolUse:  modelcall.ToolUseForbidden,
		Provenance: &modelcall.PromptProvenance{
			Sources: []modelcall.PromptSourceEntry{
				{SourceID: "tools:read_file", Tier: modelcall.PromptSourceTierTools, MessageIndex: -1},
			},
		},
	}
	body, err := encodeChatCompletionRequestWithProvenance(req, p, false, controlOpts{})
	if err != nil {
		t.Fatalf("encode request: %v", err)
	}
	if strings.Contains(string(body), `"tools"`) {
		t.Fatalf("expected tools to be omitted from wire body, got %s", body)
	}
	for _, block := range req.Provenance.WireBlocks {
		if block.Section == modelcall.ModelInputTools {
			t.Fatalf("wire provenance listed omitted tools block: %+v", block)
		}
	}
}
