package openaicompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOpenAICompatStreamAndNonStreamToolArgsDiagnostics(t *testing.T) {
	t.Parallel()

	nonStreamRaw := `{"path":"a.txt","content":"SECRET_RAW_ARG_PAYLOAD_NONSTREAM`
	streamRaw := `{"path":"b.txt","content":"SECRET_RAW_ARG_PAYLOAD_STREAM_EXTRA`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			rawJSON, _ := json.Marshal(streamRaw)
			_, _ = fmt.Fprintf(w,
				"data: {\"id\":\"gen-stream\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_same_wire\",\"type\":\"function\",\"function\":{\"name\":\"write\",\"arguments\":%s}}]}}]}\n\n",
				rawJSON,
			)
			_, _ = fmt.Fprint(w,
				"data: {\"id\":\"gen-stream\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"length\"}]}\n\n",
			)
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"id": "gen-nonstream",
			"choices": []map[string]any{{
				"index":         0,
				"finish_reason": "length",
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{{
						"id":   "call_same_wire",
						"type": "function",
						"function": map[string]any{
							"name":      "write",
							"arguments": nonStreamRaw,
						},
					}},
				},
			}},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	provider := New(Config{
		ID:      "openai",
		BaseURL: srv.URL,
		APIKey:  "test-key",
		Model:   "gpt-4o",
	})

	req := modelcall.CompletionRequest{
		Model: "gpt-4o",
		Messages: []api.Message{{
			Role:    api.MessageRoleUser,
			Content: "write file",
		}},
	}

	// Non-stream path.
	comp, err := provider.Complete(context.Background(), req)
	var nonStreamTrunc *failure.ProviderOutputTruncatedError
	if !errors.As(err, &nonStreamTrunc) {
		t.Fatalf("Complete err = %v, want *failure.ProviderOutputTruncatedError", err)
	}
	if !nonStreamTrunc.ToolCallTruncated || nonStreamTrunc.TruncatedToolName != "write" || nonStreamTrunc.TruncatedArgsBytes != len(nonStreamRaw) {
		t.Fatalf("non-stream truncErr = %+v, want bytes=%d", nonStreamTrunc, len(nonStreamRaw))
	}
	if strings.Contains(nonStreamTrunc.Error(), "SECRET_RAW_ARG_PAYLOAD_NONSTREAM") {
		t.Fatalf("non-stream error leaked raw arguments: %q", nonStreamTrunc.Error())
	}
	if comp == nil || len(comp.ToolCalls) != 1 {
		t.Fatalf("non-stream completion tool calls = %+v, want 1", comp)
	}
	nonStreamSum := observability.SummarizeLLMCompletionForTools("", comp.ToolCalls, nil, comp.ToolArgsDiagnostics)
	if len(nonStreamSum.ToolCalls) != 1 || nonStreamSum.ToolCalls[0].RawArgsBytes == nil || *nonStreamSum.ToolCalls[0].RawArgsBytes != len(nonStreamRaw) {
		t.Fatalf("non-stream summary RawArgsBytes = %+v, want %d", nonStreamSum.ToolCalls, len(nonStreamRaw))
	}
	nonStreamWithoutDiags := observability.SummarizeLLMCompletionForTools("", comp.ToolCalls, nil, nil)
	if len(nonStreamWithoutDiags.ToolCalls) != 1 || nonStreamWithoutDiags.ToolCalls[0].RawArgsBytes != nil {
		t.Fatalf("non-stream summary without diagnostics should have nil RawArgsBytes, got %+v", nonStreamWithoutDiags.ToolCalls)
	}

	// Stream path.
	ch, err := provider.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("Stream error: %v", err)
	}
	var terminal modelcall.StreamChunk
	for chunk := range ch {
		if chunk.Done {
			terminal = chunk
		}
	}
	var streamTrunc *failure.ProviderOutputTruncatedError
	if !errors.As(terminal.Err, &streamTrunc) {
		t.Fatalf("Stream terminal.Err = %v, want *failure.ProviderOutputTruncatedError", terminal.Err)
	}
	if !streamTrunc.ToolCallTruncated || streamTrunc.TruncatedToolName != "write" || streamTrunc.TruncatedArgsBytes != len(streamRaw) {
		t.Fatalf("stream truncErr = %+v, want bytes=%d", streamTrunc, len(streamRaw))
	}
	if strings.Contains(streamTrunc.Error(), "SECRET_RAW_ARG_PAYLOAD_STREAM_EXTRA") {
		t.Fatalf("stream error leaked raw arguments: %q", streamTrunc.Error())
	}
	streamSum := observability.SummarizeLLMCompletionForTools("", terminal.ToolCalls, nil, terminal.ToolArgsDiagnostics)
	if len(streamSum.ToolCalls) != 1 || streamSum.ToolCalls[0].RawArgsBytes == nil || *streamSum.ToolCalls[0].RawArgsBytes != len(streamRaw) {
		t.Fatalf("stream summary RawArgsBytes = %+v, want %d", streamSum.ToolCalls, len(streamRaw))
	}
	streamSumJSON, err := json.Marshal(streamSum)
	if err != nil {
		t.Fatalf("marshal stream summary: %v", err)
	}
	if strings.Contains(string(streamSumJSON), "SECRET_RAW_ARG_PAYLOAD_STREAM_EXTRA") {
		t.Fatalf("stream summary JSON leaked raw arguments: %s", streamSumJSON)
	}

	// Concurrent stream and non-stream completions with identical wire ID stay isolated.
	var wg sync.WaitGroup
	errCh := make(chan string, 16)
	for range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, cErr := provider.Complete(context.Background(), req)
			var te *failure.ProviderOutputTruncatedError
			if !errors.As(cErr, &te) || te.TruncatedArgsBytes != len(nonStreamRaw) {
				errCh <- fmt.Sprintf("concurrent non-stream got %v", cErr)
			}
		}()
		go func() {
			defer wg.Done()
			sCh, sErr := provider.Stream(context.Background(), req)
			if sErr != nil {
				errCh <- fmt.Sprintf("concurrent stream start: %v", sErr)
				return
			}
			var last modelcall.StreamChunk
			for c := range sCh {
				if c.Done {
					last = c
				}
			}
			var te *failure.ProviderOutputTruncatedError
			if !errors.As(last.Err, &te) || te.TruncatedArgsBytes != len(streamRaw) {
				errCh <- fmt.Sprintf("concurrent stream got %v", last.Err)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
}
