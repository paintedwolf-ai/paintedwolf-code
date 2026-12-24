package llm

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// wireAnswer is one protocol's spelling of an answer that thinks, writes "text"
// and calls read with path "a", for 7 prompt and 3 completion tokens. %s is how
// it ended.
type wireAnswer struct {
	whole       string
	stream      string
	contentType string
	limits      []string
	// stated is the start of a stream that has already reported tokens, and
	// broken holds ways it may fail from there.
	stated string
	broken map[string]string
}

func answerOnTheWire(kind string) wireAnswer {
	switch kind {
	case "anthropic":
		stated := `data: {"type":"message_start","message":{"usage":{"input_tokens":7,"output_tokens":3}}}` + "\n\n"
		return wireAnswer{
			whole: `{"content":[{"type":"thinking","thinking":"why","signature":"s"},{"type":"text","text":"text"},{"type":"tool_use","id":"t","name":"read","input":{"path":"a"}}],"stop_reason":"%s","usage":{"input_tokens":7,"output_tokens":3}}`,
			stream: stated +
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}` + "\n\n" +
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"why"}}` + "\n\n" +
				`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"text"}}` + "\n\n" +
				`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"t","name":"read"}}` + "\n\n" +
				`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"a\"}"}}` + "\n\n" +
				`data: {"type":"message_delta","delta":{"stop_reason":"%s"},"usage":{"output_tokens":3}}` + "\n\n" +
				`data: {"type":"message_stop"}` + "\n\n",
			contentType: "text/event-stream",
			limits:      []string{"max_tokens", "model_context_window_exceeded"},
			stated:      stated,
			broken: map[string]string{
				"unreadable frame": "data: {\n\n",
				"error frame":      `data: {"type":"error","error":{"type":"overloaded_error"}}` + "\n\n",
				"early end":        "",
			},
		}
	case "vertex-express":
		stated := `data: {"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":3}}` + "\n\n"
		return wireAnswer{
			whole: `{"candidates":[{"content":{"parts":[{"text":"why","thought":true},{"text":"text"},{"functionCall":{"name":"read","args":{"path":"a"}}}]},"finishReason":"%s"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":3}}`,
			stream: stated +
				`data: {"candidates":[{"content":{"parts":[{"text":"why","thought":true},{"text":"text"}]}}]}` + "\n\n" +
				`data: {"candidates":[{"content":{"parts":[{"functionCall":{"name":"read","args":{"path":"a"}}}]},"finishReason":"%s"}]}` + "\n\n",
			contentType: "text/event-stream",
			limits:      []string{"MAX_TOKENS"},
			stated:      stated,
			broken:      map[string]string{"unreadable frame": "data: {\n\n", "early end": ""},
		}
	case "ollama":
		stated := `{"message":{"content":"half"},"prompt_eval_count":7,"eval_count":3}` + "\n"
		return wireAnswer{
			whole: `{"message":{"thinking":"why","content":"text","tool_calls":[{"function":{"name":"read","arguments":{"path":"a"}}}]},"done":true,"done_reason":"%s","prompt_eval_count":7,"eval_count":3}`,
			stream: `{"message":{"thinking":"why"}}` + "\n" +
				`{"message":{"content":"text","tool_calls":[{"function":{"name":"read","arguments":{"path":"a"}}}]}}` + "\n" +
				`{"message":{},"done":true,"done_reason":"%s","prompt_eval_count":7,"eval_count":3}` + "\n",
			contentType: "application/x-ndjson",
			limits:      []string{"length"},
			stated:      stated,
			broken: map[string]string{
				"unreadable frame": "{\n",
				"error frame":      `{"error":"failed"}` + "\n",
				"early end":        "",
			},
		}
	case "bedrock":
		whole := `{"output":{"message":{"role":"assistant","content":[{"reasoningContent":{"reasoningText":{"text":"why"}}},{"text":"text"},{"toolUse":{"toolUseId":"t","name":"read","input":{"path":"a"}}}]}},"stopReason":"%s","usage":{"inputTokens":7,"outputTokens":3,"totalTokens":10}}`
		return wireAnswer{
			whole: whole, stream: whole, contentType: "application/json",
			limits: []string{"max_tokens", "model_context_window_exceeded"},
		}
	default:
		stated := `data: {"choices":[{"delta":{"content":"half"}}],"usage":{"prompt_tokens":7,"completion_tokens":3}}` + "\n\n"
		return wireAnswer{
			whole: `{"choices":[{"message":{"role":"assistant","reasoning_content":"why","content":"text","tool_calls":[{"id":"t","type":"function","function":{"name":"read","arguments":"{\"path\":\"a\"}"}}]},"finish_reason":"%s"}],"usage":{"prompt_tokens":7,"completion_tokens":3}}`,
			stream: `data: {"choices":[{"delta":{"reasoning_content":"why"}}]}` + "\n\n" +
				`data: {"choices":[{"delta":{"content":"text"}}]}` + "\n\n" +
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"t","type":"function","function":{"name":"read","arguments":"{\"path\":\"a\"}"}}]}}]}` + "\n\n" +
				`data: {"choices":[{"delta":{},"finish_reason":"%s"}]}` + "\n\n" +
				`data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}` + "\n\n" +
				"data: [DONE]\n\n",
			contentType: "text/event-stream",
			limits:      []string{"length"},
			stated:      stated,
			broken: map[string]string{
				"unreadable frame": "data: {\n\n",
				"unreadable call":  `data: {"choices":[{"delta":{"tool_calls":[{"index":-1,"function":{"name":"read"}}]}}]}` + "\n\n",
				"error frame":      `data: {"error":{"message":"failed"}}` + "\n\n",
				"early end":        "",
			},
		}
	}
}

// answerFrom serves body to one request and returns what the provider reports.
func answerFrom(t *testing.T, kind, contentType, body string, stream bool) (*modelcall.Completion, error) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	provider := buildFaultConformanceProvider(t, kind, server.URL)
	req := modelcall.CompletionRequest{Model: "m", Messages: []api.Message{{Role: api.MessageRoleUser, Content: "ping"}}}
	if !stream {
		return provider.Complete(t.Context(), req)
	}
	chunks, err := provider.Stream(t.Context(), req)
	testutil.FailErr(t, "open stream", err)
	completion, _, err := modelcall.CollectStream(chunks)
	return completion, err
}

func eachHTTPKind(t *testing.T, check func(t *testing.T, kind string, wire wireAnswer)) {
	t.Helper()
	kinds, err := providerkind.Load()
	testutil.FailErr(t, "load provider kinds", err)
	for _, kind := range kinds.Names() {
		if spec, _ := kinds.Lookup(kind); spec.BundledRuntime() {
			continue
		}
		t.Run(kind, func(t *testing.T) { check(t, kind, answerOnTheWire(kind)) })
	}
}

func statedTokens(completion *modelcall.Completion) (prompt, completed int) {
	if completion == nil {
		return 0, 0
	}
	return completion.Usage.PromptTokens, completion.Usage.CompletionTokens
}

// Every provider hands on the whole answer, however it was sent and ended.
func TestEveryProviderHandsOnTheWholeAnswer(t *testing.T) {
	eachHTTPKind(t, func(t *testing.T, kind string, wire wireAnswer) {
		for _, reason := range append([]string{"finished"}, wire.limits...) {
			sent := map[string]struct {
				contentType, body string
				stream            bool
			}{
				"whole":    {"application/json", fmt.Sprintf(wire.whole, reason), false},
				"streamed": {wire.contentType, fmt.Sprintf(wire.stream, reason), true},
			}
			for name, answer := range sent {
				t.Run(name+"/"+reason, func(t *testing.T) {
					got, err := answerFrom(t, kind, answer.contentType, answer.body, answer.stream)
					if _, limited := failure.AsProviderOutputTruncated(err); err != nil && !limited {
						t.Fatalf("answer failed: %v", err)
					}
					if got == nil {
						t.Fatal("no answer")
					}
					if got.FinishReason != reason {
						t.Errorf("ended = %q, want %q", got.FinishReason, reason)
					}
					if limited := failure.IsOutputLimitFinishReason(got.FinishReason); limited != (reason != "finished") {
						t.Errorf("cut off at a limit = %t", limited)
					}
					if got.Content != "text" || got.Reasoning != "why" {
						t.Errorf("text = %q, reasoning = %q", got.Content, got.Reasoning)
					}
					if len(got.ToolCalls) != 1 || got.ToolCalls[0].Name != "read" || got.ToolCalls[0].Args["path"] != "a" {
						t.Errorf("tool calls = %+v", got.ToolCalls)
					}
					if prompt, completed := statedTokens(got); prompt != 7 || completed != 3 {
						t.Errorf("tokens = %d and %d, want 7 and 3", prompt, completed)
					}
				})
			}
		}
	})
}

// A stream that fails still reports the tokens it stated before.
func TestFailedStreamsKeepTheTokensTheyStated(t *testing.T) {
	eachHTTPKind(t, func(t *testing.T, kind string, wire wireAnswer) {
		for name, rest := range wire.broken {
			t.Run(strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
				got, err := answerFrom(t, kind, wire.contentType, wire.stated+rest, true)
				if err == nil {
					t.Fatal("the broken stream counted as an answer")
				}
				if prompt, completed := statedTokens(got); prompt != 7 || completed != 3 {
					t.Errorf("tokens = %d and %d, want 7 and 3", prompt, completed)
				}
			})
		}
	})
}
