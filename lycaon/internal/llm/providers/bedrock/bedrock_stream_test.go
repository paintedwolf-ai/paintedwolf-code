package bedrock

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func collectBedrockStream(t *testing.T, ch <-chan modelcall.StreamChunk) (string, []api.ToolCall, modelcall.TokenUsage) {
	t.Helper()
	var content string
	var calls []api.ToolCall
	var usage modelcall.TokenUsage
	for chunk := range ch {
		testutil.FailErr(t, "stream chunk", chunk.Err)
		content += chunk.Content
		calls = append(calls, chunk.ToolCalls...)
		if chunk.Usage.Present {
			usage = chunk.Usage
		}
	}
	return content, calls, usage
}

func TestBedrockStreamMatchesCompleteAcrossMixedTextAndToolCalls(t *testing.T) {
	cases := []struct {
		name        string
		body        map[string]any
		wantContent string
		wantCalls   int
	}{
		{
			name: "mixed_text_and_tool_call",
			body: map[string]any{
				"output": map[string]any{
					"message": map[string]any{
						"role": "assistant",
						"content": []map[string]any{
							{"text": "Checking main.go before editing."},
							{"toolUse": map[string]any{
								"toolUseId": "tu-1",
								"name":      "read",
								"input":     map[string]any{"path": "main.go"},
							}},
						},
					},
				},
				"stopReason": "tool_use",
				"usage":      map[string]any{"inputTokens": 12, "outputTokens": 7, "totalTokens": 19},
			},
			wantContent: "Checking main.go before editing.",
			wantCalls:   1,
		},
		{
			name: "text_only",
			body: map[string]any{
				"output": map[string]any{
					"message": map[string]any{
						"role":    "assistant",
						"content": []map[string]any{{"text": "All checks passed."}},
					},
				},
				"stopReason": "end_turn",
				"usage":      map[string]any{"inputTokens": 8, "outputTokens": 4, "totalTokens": 12},
			},
			wantContent: "All checks passed.",
			wantCalls:   0,
		},
		{
			name: "calls_only",
			body: map[string]any{
				"output": map[string]any{
					"message": map[string]any{
						"role": "assistant",
						"content": []map[string]any{
							{"toolUse": map[string]any{
								"toolUseId": "tu-2",
								"name":      "list",
								"input":     map[string]any{"dir": "."},
							}},
						},
					},
				},
				"stopReason": "tool_use",
				"usage":      map[string]any{"inputTokens": 9, "outputTokens": 3, "totalTokens": 12},
			},
			wantContent: "",
			wantCalls:   1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(tc.body)
			testutil.FailErr(t, "marshal response", err)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(encoded)
			}))
			defer srv.Close()

			provider := New("bedrock", "us-east-1", "", nil).WithEndpoint(srv.URL)
			req := modelcall.CompletionRequest{
				Model: "us.anthropic.claude-sonnet-4-20250514-v1:0",
				Messages: []api.Message{
					{Role: api.MessageRoleUser, Content: "inspect main.go"},
				},
			}

			completed, err := provider.Complete(t.Context(), req)
			testutil.FailErr(t, "complete", err)
			if completed.Content != tc.wantContent || len(completed.ToolCalls) != tc.wantCalls {
				t.Fatalf("complete = content %q calls %d, want content %q calls %d",
					completed.Content, len(completed.ToolCalls), tc.wantContent, tc.wantCalls)
			}

			streamCh, err := provider.Stream(t.Context(), req)
			testutil.FailErr(t, "stream", err)
			gotContent, gotCalls, gotUsage := collectBedrockStream(t, streamCh)

			if gotContent != completed.Content {
				t.Fatalf("stream content = %q, want complete content %q", gotContent, completed.Content)
			}
			if len(gotCalls) != len(completed.ToolCalls) {
				t.Fatalf("stream tool calls count = %d, want complete %d", len(gotCalls), len(completed.ToolCalls))
			}
			for i := range gotCalls {
				if gotCalls[i].Name != completed.ToolCalls[i].Name ||
					gotCalls[i].WireID != completed.ToolCalls[i].WireID ||
					!reflect.DeepEqual(gotCalls[i].Args, completed.ToolCalls[i].Args) {
					t.Fatalf("stream tool call[%d] = %+v, want complete %+v", i, gotCalls[i], completed.ToolCalls[i])
				}
			}
			if gotUsage != completed.Usage {
				t.Fatalf("stream usage = %+v, want complete %+v", gotUsage, completed.Usage)
			}
		})
	}
}
