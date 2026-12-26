package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	bedrockprovider "github.com/lycaon/lycaon/internal/llm/providers/bedrock"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type promptCacheExpect int

const (
	promptCacheCheckNone promptCacheExpect = iota
	promptCacheRequireKey
	promptCacheForbidKey
)

type openAICompatConformanceCase struct {
	kind              string
	skip              string
	wantBearer        bool
	wantAzureAPIKey   bool
	promptCache       promptCacheExpect
	cloudflareAccount bool
}

func openAICompatConformanceCases() []openAICompatConformanceCase {
	return []openAICompatConformanceCase{
		{kind: "openai", wantBearer: true, promptCache: promptCacheRequireKey},
		{kind: "openai-compatible", wantBearer: true, promptCache: promptCacheForbidKey},
		{kind: "fireworks", wantBearer: true, promptCache: promptCacheRequireKey},
		{kind: "deepinfra", wantBearer: true, promptCache: promptCacheForbidKey},
		{kind: "together", wantBearer: true, promptCache: promptCacheForbidKey},
		{kind: "openrouter", wantBearer: true, promptCache: promptCacheRequireKey},
		{kind: "gemini", wantBearer: true, promptCache: promptCacheForbidKey},
		{kind: "azure", wantAzureAPIKey: true, promptCache: promptCacheRequireKey},
		{kind: "litellm-proxy", wantBearer: true, promptCache: promptCacheForbidKey},
		{kind: "lmstudio", wantBearer: true, promptCache: promptCacheForbidKey},
		{kind: "omlx", wantBearer: true, promptCache: promptCacheForbidKey},
		{kind: "cloudflare-workers-ai", wantBearer: true, promptCache: promptCacheForbidKey, cloudflareAccount: true},
		{kind: "scaleway", wantBearer: true, promptCache: promptCacheForbidKey},
		{kind: "vertex", wantBearer: true, promptCache: promptCacheForbidKey},
		{kind: "mistral", wantBearer: true, promptCache: promptCacheForbidKey},
		{kind: "cerebras", wantBearer: true, promptCache: promptCacheForbidKey},
		{kind: "doubleword", wantBearer: true, promptCache: promptCacheForbidKey},
	}
}

func driverConformanceCoverage() map[string]string {
	covered := map[string]string{
		"anthropic":      "TestAnthropicDriverConformance",
		"nativegen":      "providers/nativegen: TestNativeProcessResponseConformance",
		"bedrock":        "covered by unit wire tests in bedrock_test.go",
		"ollama":         "native driver; covered by ollama_test.go",
		"vertex-express": "TestVertexExpressDriverConformance",
	}
	for _, c := range openAICompatConformanceCases() {
		if c.skip != "" {
			covered[c.kind] = c.skip
		} else {
			covered[c.kind] = "TestOpenAICompatDriverConformance"
		}
	}
	return covered
}

func TestDriverFactoriesConformanceCoverage(t *testing.T) {
	covered := driverConformanceCoverage()
	kinds, err := providerkind.Load()
	testutil.FailErr(t, "load provider kinds", err)
	for _, kind := range kinds.Names() {
		if _, ok := covered[kind]; !ok {
			t.Errorf("provider kind %q has no conformance entry — add httptest matrix or explicit skip reason", kind)
		}
	}
}

func TestOpenAICompatDriverConformance(t *testing.T) {
	for _, tc := range openAICompatConformanceCases() {
		t.Run(tc.kind, func(t *testing.T) {
			if tc.skip != "" {
				t.Skip(tc.skip)
			}
			runOpenAICompatConformance(t, tc)
		})
	}
}

func runOpenAICompatConformance(t *testing.T, tc openAICompatConformanceCase) {
	t.Helper()
	const apiKey = "conformance-key"
	const sessionID = "sess-conformance"

	var gotAuth string
	var gotAzureKey string
	var gotBodies []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "chat/completions") {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		gotAzureKey = r.Header.Get("api-key")
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		gotBodies = append(gotBodies, string(body))

		resp := map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{
					"role":    "assistant",
					"content": "pong",
				},
			}},
			"usage": map[string]any{
				"prompt_tokens":     3,
				"completion_tokens": 1,
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)

	baseURL := srv.URL
	if tc.cloudflareAccount {
		baseURL = srv.URL + "/accounts/conftest/ai/v1"
	}

	provider := buildConformanceProvider(t, tc.kind, baseURL, apiKey)
	completion, err := provider.Complete(context.Background(), modelcall.CompletionRequest{
		Model: "m",
		Messages: []api.Message{{
			Role:    api.MessageRoleUser,
			Content: "ping",
		}},
	})
	testutil.FailErr(t, "Complete", err)
	if completion.Content == "" && len(completion.ToolCalls) == 0 {
		t.Fatal("expected non-empty content or tool calls")
	}

	if tc.wantBearer {
		if gotAuth != "Bearer "+apiKey {
			t.Fatalf("Authorization = %q, want Bearer %q", gotAuth, apiKey)
		}
	}
	if tc.wantAzureAPIKey {
		if gotAzureKey != apiKey {
			t.Fatalf("api-key = %q, want %q", gotAzureKey, apiKey)
		}
		if gotAuth != "" {
			t.Fatalf("azure must not send Authorization, got %q", gotAuth)
		}
	}

	switch tc.promptCache {
	case promptCacheRequireKey, promptCacheForbidKey:
		if len(gotBodies) == 0 {
			t.Fatal("expected captured request body")
		}
		_, err := provider.Complete(context.Background(), modelcall.CompletionRequest{
			Model: "m",
			Messages: []api.Message{{
				Role:    api.MessageRoleUser,
				Content: "cache probe",
			}},
			Debug: modelcall.RequestDebug{SessionID: sessionID},
		})
		testutil.FailErr(t, "Complete with session", err)
		if len(gotBodies) < 2 {
			t.Fatal("expected second request body for prompt-cache probe")
		}
		body := gotBodies[1]
		hasKey := strings.Contains(body, `"prompt_cache_key":"`+sessionID+`"`) ||
			strings.Contains(body, `"prompt_cache_key": "`+sessionID+`"`)
		switch tc.promptCache {
		case promptCacheRequireKey:
			if !hasKey {
				t.Fatalf("expected prompt_cache_key for session %q in body: %s", sessionID, body)
			}
		case promptCacheForbidKey:
			if strings.Contains(body, "prompt_cache_key") {
				t.Fatalf("prompt_cache_key must not be sent for kind %q: %s", tc.kind, body)
			}
		case promptCacheCheckNone:
		}
	case promptCacheCheckNone:
	}
}

func buildConformanceProvider(t *testing.T, kind, baseURL, apiKey string) modelcall.Provider {
	t.Helper()
	entry := CatalogEntry{
		ID:      kind,
		Kind:    kind,
		BaseURL: baseURL,
		Models:  []modelinfo.Entry{{ID: "m"}},
	}
	policy := shippedPromptCache(t)[kind]
	switch kind {
	case "cloudflare-workers-ai":
		return attachPromptCache(openaicompat.NewCloudflare(entry.ID, entry.BaseURL, entry.Models, apiKey, openaicompat.NewCloudflareUsageCache(), fixtureDiscoveryClient(t)), policy)
	case "vertex":
		return attachPromptCache(openaicompat.New(entry.ID, baseURL, apiKey, entry.Models).
			WithProfile(providerprofile.Vertex()), policy)
	default:
		provider, err := driverFactories.Build(context.Background(), kind, providerBuild{
			entry: entry, apiKey: apiKey,
		})
		if err != nil {
			t.Fatalf("build conformance provider: %v", err)
		}
		if bp, ok := provider.(*bedrockprovider.Provider); ok {
			bp.WithEndpoint(baseURL)
		}
		return attachPromptCache(provider, policy)
	}
}

func driverPartialStreamFrame(kind string) (contentType, frame string) {
	switch kind {
	case "anthropic":
		return "text/event-stream", "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"half\"}}\n\n"
	case "vertex-express":
		return "text/event-stream", "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"half\"}]}}]}\n\n"
	case "ollama":
		return "application/x-ndjson", "{\"message\":{\"content\":\"half\"},\"done\":false}\n"
	case "bedrock":
		return "application/json", "{\"output\":{\"message\":{\"role\":\"assistant\",\"content\":[{\"text\":\"half"
	default:
		return "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"half\"}}]}\n\n"
	}
}

func buildFaultConformanceProvider(t *testing.T, kind, srvURL string) modelcall.Provider {
	t.Helper()
	baseURL := srvURL
	switch kind {
	case "cloudflare-workers-ai":
		baseURL = srvURL + "/accounts/conftest/ai/v1"
	case "vertex-express", "ollama":
		baseURL = srvURL + "/v1"
	}
	return buildConformanceProvider(t, kind, baseURL, "conformance-key")
}

func abortConformanceBody(w http.ResponseWriter, contentType, partial string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", "4096")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(partial))
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	if hijacker, ok := w.(http.Hijacker); ok {
		if conn, _, err := hijacker.Hijack(); err == nil {
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetLinger(0)
			}
			_ = conn.Close()
		}
	}
}

func TestHTTPDriversInterruptedAndEmptyConformance(t *testing.T) {
	req := modelcall.CompletionRequest{
		Model:    "m",
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "ping"}},
	}
	kinds, err := providerkind.Load()
	testutil.FailErr(t, "load provider kinds", err)
	for _, kind := range kinds.Names() {
		if spec, _ := kinds.Lookup(kind); spec.BundledRuntime() {
			continue
		}
		t.Run(kind, func(t *testing.T) {
			contentType, partialFrame := driverPartialStreamFrame(kind)

			t.Run("complete broken body after headers", func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					abortConformanceBody(w, "application/json", `{"broken":`)
				}))
				defer srv.Close()

				p := buildFaultConformanceProvider(t, kind, srv.URL)
				_, err := p.Complete(t.Context(), req)
				if _, ok := failure.AsProviderResponseInterrupted(err); !ok {
					t.Fatalf("kind %s Complete err = %v, want ProviderResponseInterruptedError", kind, err)
				}
			})

			t.Run("stream mid-stream connection reset", func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					abortConformanceBody(w, contentType, partialFrame)
				}))
				defer srv.Close()

				p := buildFaultConformanceProvider(t, kind, srv.URL)
				ch, err := p.Stream(t.Context(), req)
				testutil.FailErr(t, "open stream", err)
				_, _, err = modelcall.CollectStream(ch)
				if _, ok := failure.AsProviderResponseInterrupted(err); !ok {
					t.Fatalf("kind %s Stream reset err = %v, want ProviderResponseInterruptedError", kind, err)
				}
			})

			if kind == "bedrock" {
				t.Run("empty converse completion", func(t *testing.T) {
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						_, _ = io.Copy(io.Discard, r.Body)
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"output":{"message":{"role":"assistant","content":[]}},"stopReason":"end_turn"}`))
					}))
					defer srv.Close()

					p := buildFaultConformanceProvider(t, kind, srv.URL)
					ch, err := p.Stream(t.Context(), req)
					testutil.FailErr(t, "open stream", err)
					_, _, err = modelcall.CollectStream(ch)
					empty, ok := failure.AsProviderEmptyCompletion(err)
					if !ok || !empty.Retryable {
						t.Fatalf("kind %s empty stream err = %v, want retryable ProviderEmptyCompletionError", kind, err)
					}
				})
				return
			}

			t.Run("stream closes after output without terminal event", func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", contentType)
					_, _ = w.Write([]byte(partialFrame))
				}))
				defer srv.Close()

				p := buildFaultConformanceProvider(t, kind, srv.URL)
				ch, err := p.Stream(t.Context(), req)
				testutil.FailErr(t, "open stream", err)
				_, _, err = modelcall.CollectStream(ch)
				if _, ok := failure.AsProviderResponseInterrupted(err); !ok || !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("kind %s Stream missing terminal err = %v, want ProviderResponseInterruptedError wrapping unexpected EOF", kind, err)
				}
			})

			t.Run("stream closes before any output", func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", contentType)
					w.WriteHeader(http.StatusOK)
				}))
				defer srv.Close()

				p := buildFaultConformanceProvider(t, kind, srv.URL)
				ch, err := p.Stream(t.Context(), req)
				testutil.FailErr(t, "open stream", err)
				_, _, err = modelcall.CollectStream(ch)
				empty, ok := failure.AsProviderEmptyCompletion(err)
				if !ok || !empty.Retryable {
					t.Fatalf("kind %s empty stream err = %v, want retryable ProviderEmptyCompletionError", kind, err)
				}
			})
		})
	}
}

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
