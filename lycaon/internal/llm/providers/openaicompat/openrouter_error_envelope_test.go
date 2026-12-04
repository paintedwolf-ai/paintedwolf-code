package openaicompat

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func assertProviderStreamFailure(t *testing.T, err error, wantProvider, wantModel, wantCode, wantMessage string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected provider failure error, got nil")
	}
	interrupted, ok := failure.AsProviderResponseInterrupted(err)
	if !ok {
		t.Fatalf("error = %T (%v), want *failure.ProviderResponseInterruptedError", err, err)
	}
	if interrupted.ProviderID != wantProvider || interrupted.Model != wantModel {
		t.Fatalf("interrupted identity = %s/%s, want %s/%s", interrupted.ProviderID, interrupted.Model, wantProvider, wantModel)
	}
	code, coded := noticeerr.CodeOf(err)
	if !coded || code != api.NoticeCodeProviderResponseInterrupted {
		t.Fatalf("notice code = %q (coded=%t), want %q", code, coded, api.NoticeCodeProviderResponseInterrupted)
	}
	var streamErr *providerretry.ProviderStreamError
	if !errors.As(err, &streamErr) {
		t.Fatalf("error = %v, want cause *providerretry.ProviderStreamError", err)
	}
	if streamErr.Code != wantCode || streamErr.Message != wantMessage {
		t.Fatalf("stream error = {Code:%q Message:%q}, want {Code:%q Message:%q}", streamErr.Code, streamErr.Message, wantCode, wantMessage)
	}
}

func TestOpenRouterErrorEnvelopesAcrossAllSurfaces(t *testing.T) {
	req := modelcall.CompletionRequest{
		Model:    "fixture",
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "fixture"}},
	}
	const failureJSON = `{"message":"fixture backend unavailable","code":503}`
	const usageJSON = `{"prompt_tokens":19,"completion_tokens":7,"total_tokens":26}`

	for _, surface := range []string{"complete", "stream-json", "stream-sse"} {
		for _, shape := range []string{"top", "choice", "top-overrides-choice"} {
			t.Run(surface+"/"+shape, func(t *testing.T) {
				var jsonBody string
				wantFinish := ""
				switch shape {
				case "top":
					jsonBody = fmt.Sprintf(`{"error":%s,"usage":%s}`, failureJSON, usageJSON)
				case "choice":
					field := "message"
					if surface == "stream-sse" {
						field = "delta"
					}
					wantFinish = "error"
					jsonBody = fmt.Sprintf(`{"choices":[{"%s":{"content":"partial","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read","arguments":"{\"path\":\"a\"}"}}]},"error":%s,"finish_reason":"error"}],"usage":%s}`, field, failureJSON, usageJSON)
				case "top-overrides-choice":
					field := "message"
					if surface == "stream-sse" {
						field = "delta"
					}
					wantFinish = "error"
					jsonBody = fmt.Sprintf(`{"error":%s,"choices":[{"%s":{"content":"partial"},"error":{"message":"choice error should lose","code":500},"finish_reason":"error"}],"usage":%s}`, failureJSON, field, usageJSON)
				}

				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if surface == "stream-sse" {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", jsonBody)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, jsonBody)
				}))
				defer server.Close()

				p := newFixtureProvider(t, "openrouter-1", server.URL, "test", []modelinfo.Entry{{ID: "fixture"}})
				p.profile = providerprofile.Openrouter()

				if surface == "complete" {
					ans, err := p.Complete(t.Context(), req)
					assertProviderStreamFailure(t, err, "openrouter-1", "fixture", "503", "fixture backend unavailable")
					if ans == nil {
						t.Fatal("expected usage-bearing completion shell on error")
					}
					if ans.Content != "" || len(ans.ToolCalls) != 0 {
						t.Fatalf("error envelope leaked payload: content=%q tool_calls=%+v", ans.Content, ans.ToolCalls)
					}
					if ans.FinishReason != wantFinish {
						t.Fatalf("finish_reason = %q, want %q", ans.FinishReason, wantFinish)
					}
					if ans.Usage.PromptTokens != 19 || ans.Usage.CompletionTokens != 7 {
						t.Fatalf("usage = %+v, want prompt=19 completion=7", ans.Usage)
					}
					return
				}

				stream, err := p.Stream(t.Context(), req)
				testutil.FailErr(t, "open stream", err)
				var content string
				var nonProgressToolCalls []api.ToolCall
				var terminal modelcall.StreamChunk
				var terminalCount int
				for chunk := range stream {
					content += chunk.Content
					if len(chunk.ToolCalls) > 0 && !chunk.Progress {
						nonProgressToolCalls = append(nonProgressToolCalls, chunk.ToolCalls...)
					}
					if chunk.Done {
						terminal = chunk
						terminalCount++
					}
				}
				if terminalCount != 1 {
					t.Fatalf("terminal chunks = %d, want 1", terminalCount)
				}
				assertProviderStreamFailure(t, terminal.Err, "openrouter-1", "fixture", "503", "fixture backend unavailable")
				if content != "" {
					t.Fatalf("content = %q, want empty on error-only frame", content)
				}
				if len(nonProgressToolCalls) != 0 || len(terminal.ToolCalls) != 0 {
					t.Fatalf("error envelope materialized tool calls: nonProgress=%+v terminal=%+v", nonProgressToolCalls, terminal.ToolCalls)
				}
				if terminal.FinishReason != wantFinish {
					t.Fatalf("terminal finish_reason = %q, want %q", terminal.FinishReason, wantFinish)
				}
				if terminal.Usage.PromptTokens != 19 || terminal.Usage.CompletionTokens != 7 {
					t.Fatalf("terminal usage = %+v, want prompt=19 completion=7", terminal.Usage)
				}
			})
		}
	}
}

func TestOpenRouterExplicitErrorFinishReasonWithoutDetailsFails(t *testing.T) {
	req := modelcall.CompletionRequest{
		Model:    "fixture",
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "fixture"}},
	}
	for _, surface := range []string{"complete", "stream-json", "stream-sse"} {
		t.Run(surface, func(t *testing.T) {
			field := "message"
			if surface == "stream-sse" {
				field = "delta"
			}
			body := fmt.Sprintf(`{"choices":[{"%s":{"content":"partial"},"finish_reason":"error"}],"usage":{"prompt_tokens":11,"completion_tokens":3}}`, field)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if surface == "stream-sse" {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", body)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, body)
			}))
			defer server.Close()

			p := newFixtureProvider(t, "openrouter-1", server.URL, "test", []modelinfo.Entry{{ID: "fixture"}})
			p.profile = providerprofile.Openrouter()

			if surface == "complete" {
				ans, err := p.Complete(t.Context(), req)
				assertProviderStreamFailure(t, err, "openrouter-1", "fixture", "error", "provider finished with error")
				if ans == nil || ans.Content != "" || len(ans.ToolCalls) != 0 || ans.FinishReason != "error" || ans.Usage.PromptTokens != 11 {
					t.Fatalf("ans = %+v", ans)
				}
				return
			}

			stream, err := p.Stream(t.Context(), req)
			testutil.FailErr(t, "open stream", err)
			completion, _, err := modelcall.CollectStream(stream)
			assertProviderStreamFailure(t, err, "openrouter-1", "fixture", "error", "provider finished with error")
			if completion.Content != "" || len(completion.ToolCalls) != 0 || completion.FinishReason != "error" || completion.Usage.PromptTokens != 11 {
				t.Fatalf("completion = %+v", completion)
			}
		})
	}
}

func TestOpenRouterSSEBufferedToolDeltaFollowedByFailureDoesNotEmitTool(t *testing.T) {
	req := modelcall.CompletionRequest{
		Model:    "fixture",
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "fixture"}},
	}
	cases := []struct {
		name        string
		errorFrame  string
		wantCode    string
		wantMessage string
		wantFinish  string
	}{
		{
			name:        "choice error",
			errorFrame:  `{"choices":[{"delta":{},"error":{"message":"upstream aborted","code":502},"finish_reason":"error"}],"usage":{"prompt_tokens":20,"completion_tokens":8}}`,
			wantCode:    "502",
			wantMessage: "upstream aborted",
			wantFinish:  "error",
		},
		{
			name:        "top-level error",
			errorFrame:  `{"error":{"message":"stream reset","code":503},"usage":{"prompt_tokens":20,"completion_tokens":8}}`,
			wantCode:    "503",
			wantMessage: "stream reset",
			wantFinish:  "",
		},
		{
			name:        "finish_reason error without details",
			errorFrame:  `{"choices":[{"delta":{},"finish_reason":"error"}],"usage":{"prompt_tokens":20,"completion_tokens":8}}`,
			wantCode:    "error",
			wantMessage: "provider finished with error",
			wantFinish:  "error",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"README.md\\\"}\"}}]}}]}\n\n")
				_, _ = fmt.Fprintf(w, "data: %s\n\n", tc.errorFrame)
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer server.Close()

			p := newFixtureProvider(t, "openrouter-1", server.URL, "test", []modelinfo.Entry{{ID: "fixture"}})
			p.profile = providerprofile.Openrouter()

			// Verify raw stream chunks never emit a non-progress tool call.
			rawStream, err := p.Stream(t.Context(), req)
			testutil.FailErr(t, "open raw stream", err)
			var terminal modelcall.StreamChunk
			for chunk := range rawStream {
				if len(chunk.ToolCalls) > 0 && !chunk.Progress {
					t.Fatalf("failed stream emitted finalized tool calls: %+v", chunk.ToolCalls)
				}
				if chunk.Done {
					terminal = chunk
				}
			}
			assertProviderStreamFailure(t, terminal.Err, "openrouter-1", "fixture", tc.wantCode, tc.wantMessage)
			if len(terminal.ToolCalls) != 0 {
				t.Fatalf("terminal chunk carried tool calls: %+v", terminal.ToolCalls)
			}
			if terminal.FinishReason != tc.wantFinish {
				t.Fatalf("terminal finish_reason = %q, want %q", terminal.FinishReason, tc.wantFinish)
			}
			if terminal.Usage.PromptTokens != 20 || terminal.Usage.CompletionTokens != 8 {
				t.Fatalf("terminal usage = %+v, want prompt=20 completion=8", terminal.Usage)
			}

			// Verify CollectStream also withholds buffered progress tool calls on error.
			collectedStream, err := p.Stream(t.Context(), req)
			testutil.FailErr(t, "open collected stream", err)
			completion, _, err := modelcall.CollectStream(collectedStream)
			assertProviderStreamFailure(t, err, "openrouter-1", "fixture", tc.wantCode, tc.wantMessage)
			if len(completion.ToolCalls) != 0 {
				t.Fatalf("CollectStream leaked buffered tool calls on error: %+v", completion.ToolCalls)
			}
		})
	}
}

func TestOpenRouterSSEPartialTextFollowedByFailurePreservesInterruptedTextAndErrors(t *testing.T) {
	req := modelcall.CompletionRequest{
		Model:    "fixture",
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "fixture"}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Partial \"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"answer\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"discarded\"},\"error\":{\"message\":\"upstream disconnected\",\"code\":502},\"finish_reason\":\"error\"}],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":9}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	p := newFixtureProvider(t, "openrouter-1", server.URL, "test", []modelinfo.Entry{{ID: "fixture"}})
	p.profile = providerprofile.Openrouter()

	stream, err := p.Stream(t.Context(), req)
	testutil.FailErr(t, "open stream", err)
	completion, _, err := modelcall.CollectStream(stream)
	assertProviderStreamFailure(t, err, "openrouter-1", "fixture", "502", "upstream disconnected")
	if completion.Content != "Partial answer" {
		t.Fatalf("content = %q, want previously delivered partial text only", completion.Content)
	}
	if completion.FinishReason != "error" {
		t.Fatalf("finish_reason = %q, want %q", completion.FinishReason, "error")
	}
	if completion.Usage.PromptTokens != 30 || completion.Usage.CompletionTokens != 9 {
		t.Fatalf("usage = %+v, want prompt=30 completion=9", completion.Usage)
	}
}

func TestOpenRouterEmptyChoicesWithoutErrorRemainsRetryableEmptyCompletion(t *testing.T) {
	req := modelcall.CompletionRequest{
		Model:    "fixture",
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "fixture"}},
	}
	for _, surface := range []string{"complete", "stream-json"} {
		t.Run(surface, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"choices":[]}`)
			}))
			defer server.Close()

			p := newFixtureProvider(t, "openrouter-1", server.URL, "test", []modelinfo.Entry{{ID: "fixture"}})
			p.profile = providerprofile.Openrouter()

			var err error
			if surface == "complete" {
				_, err = p.Complete(t.Context(), req)
			} else {
				var stream <-chan modelcall.StreamChunk
				stream, err = p.Stream(t.Context(), req)
				testutil.FailErr(t, "open stream", err)
				_, _, err = modelcall.CollectStream(stream)
			}
			empty, ok := failure.AsProviderEmptyCompletion(err)
			if !ok || !empty.Retryable || empty.Reason != "empty choices" {
				t.Fatalf("err = %T (%v), want retryable ProviderEmptyCompletionError(empty choices)", err, err)
			}
		})
	}
}

func TestOpenRouterValidCompletionsAndFragmentedParallelToolCallsSucceed(t *testing.T) {
	req := modelcall.CompletionRequest{
		Model:    "fixture",
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "fixture"}},
	}

	t.Run("valid completions", func(t *testing.T) {
		for _, surface := range []string{"complete", "stream-json", "stream-sse"} {
			t.Run(surface, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if surface == "stream-sse" {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"All good.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":4}}\n\n")
						_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"All good."},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":4}}`)
				}))
				defer server.Close()

				p := newFixtureProvider(t, "openrouter-1", server.URL, "test", []modelinfo.Entry{{ID: "fixture"}})
				p.profile = providerprofile.Openrouter()

				var completion *modelcall.Completion
				var err error
				if surface == "complete" {
					completion, err = p.Complete(t.Context(), req)
				} else {
					stream, openErr := p.Stream(t.Context(), req)
					testutil.FailErr(t, "open stream", openErr)
					completion, _, err = modelcall.CollectStream(stream)
				}
				testutil.FailErr(t, "valid completion failed", err)
				if completion.Content != "All good." || completion.FinishReason != "stop" || completion.Usage.PromptTokens != 10 || completion.Usage.CompletionTokens != 4 {
					t.Fatalf("completion = %+v", completion)
				}
			})
		}
	})

	t.Run("fragmented parallel tool calls", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			frames := []string{
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read","arguments":"{\"path\":"}}]}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"read","arguments":"{\"path\":"}}]}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.go\"}"}},{"index":1,"function":{"arguments":"\"b.go\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":25,"completion_tokens":14}}`,
			}
			for _, frame := range frames {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", frame)
			}
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer server.Close()

		p := newFixtureProvider(t, "openrouter-1", server.URL, "test", []modelinfo.Entry{{ID: "fixture"}})
		p.profile = providerprofile.Openrouter()

		stream, err := p.Stream(t.Context(), req)
		testutil.FailErr(t, "open parallel tool stream", err)
		completion, _, err := modelcall.CollectStream(stream)
		testutil.FailErr(t, "collect parallel tool stream", err)
		if completion.FinishReason != "tool_calls" {
			t.Fatalf("finish_reason = %q, want tool_calls", completion.FinishReason)
		}
		if len(completion.ToolCalls) != 2 {
			t.Fatalf("tool_calls = %+v, want 2", completion.ToolCalls)
		}
		if completion.ToolCalls[0].WireID != "call_a" || completion.ToolCalls[0].Name != "read" || completion.ToolCalls[0].Args["path"] != "a.go" {
			t.Fatalf("tool_calls[0] = %+v", completion.ToolCalls[0])
		}
		if completion.ToolCalls[1].WireID != "call_b" || completion.ToolCalls[1].Name != "read" || completion.ToolCalls[1].Args["path"] != "b.go" {
			t.Fatalf("tool_calls[1] = %+v", completion.ToolCalls[1])
		}
	})
}

func TestOpenRouterErrorEnvelopeWithholdsMetadataAndObjectCode(t *testing.T) {
	const marker = "SYNTHETIC_ENVELOPE_MARKER_7312"
	req := modelcall.CompletionRequest{
		Model:    "fixture",
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "fixture"}},
	}
	payloads := []struct {
		name string
		body string
	}{
		{
			name: "metadata only",
			body: `{"error":{"metadata":{"raw":"` + marker + `"}}}`,
		},
		{
			name: "object-valued code",
			body: `{"error":{"code":{"nested":"` + marker + `"}}}`,
		},
	}

	for _, payload := range payloads {
		t.Run(payload.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, payload.body)
			}))
			defer server.Close()

			p := newFixtureProvider(t, "openrouter-1", server.URL, "test", []modelinfo.Entry{{ID: "fixture"}})
			p.profile = providerprofile.Openrouter()

			_, err := p.Complete(t.Context(), req)
			assertProviderStreamFailure(t, err, "openrouter-1", "fixture", "", "")
			if strings.Contains(err.Error(), marker) {
				t.Fatalf("error leaked synthetic marker: %q", err.Error())
			}
		})
	}
}
