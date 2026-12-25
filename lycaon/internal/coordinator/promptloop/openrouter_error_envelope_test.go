package promptloop

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromptLoopInterruptedSSEWithBufferedToolCallNeverExecutesTool(t *testing.T) {
	cases := []struct {
		name        string
		handler     http.HandlerFunc
		wantCode    string
		wantMessage string
		wantPartial bool
	}{
		{
			name: "sse partial text and buffered tool call followed by choice error",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Checking file...\"}}]}\n\n")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"README.md\\\"}\"}}]}}]}\n\n")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"error\":{\"message\":\"fixture backend unavailable\",\"code\":503},\"finish_reason\":\"error\"}],\"usage\":{\"prompt_tokens\":40,\"completion_tokens\":12}}\n\n")
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			},
			wantCode:    "503",
			wantMessage: "fixture backend unavailable",
			wantPartial: true,
		},
		{
			name: "sse buffered tool call followed by explicit error finish_reason without details",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"README.md\\\"}\"}}]}}]}\n\n")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"error\"}],\"usage\":{\"prompt_tokens\":40,\"completion_tokens\":12}}\n\n")
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			},
			wantCode:    "error",
			wantMessage: "provider finished with error",
			wantPartial: false,
		},
		{
			name: "json fallback choice error with tool call",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"partial","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{\"path\":\"README.md\"}"}}]},"error":{"message":"fixture backend unavailable","code":503},"finish_reason":"error"}],"usage":{"prompt_tokens":40,"completion_tokens":12}}`)
			},
			wantCode:    "503",
			wantMessage: "fixture backend unavailable",
			wantPartial: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(tc.handler)
			defer server.Close()

			provider := openaicompat.New("openrouter-1", server.URL, "test-key", []modelinfo.Entry{{ID: "fixture"}}).
				WithProfile(providerprofile.Openrouter())
			t.Cleanup(provider.CloseIdleConnections)

			var toolExecutions atomic.Int32
			reg := toolstest.NewRegistry()
			_ = reg.Register("read", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
				toolExecutions.Add(1)
				return "should-never-run", nil
			})

			var appended []api.Message
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Context: ContextDeps{
					Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
						return settings.DefaultSessionLimits(), nil
					},
					Tools:  reg,
					Policy: &recordingToolPolicy{},
					BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
						return history, nil
					},
				},
				Model: ModelDeps{
					LLM: provider,
				},
				Projection: ProjectionDeps{
					AppendMessages: func(_ context.Context, _ string, msgs ...api.Message) error {
						appended = append(appended, msgs...)
						return nil
					},
					UpdateMessage: func(_ context.Context, _, messageID string, msg api.Message) error {
						for i := range appended {
							if appended[i].ID == messageID {
								appended[i] = msg
								return nil
							}
						}
						return nil
					},
				},
			})

			sess := &api.Session{
				ID:      "s-openrouter-err",
				Posture: api.SessionPostureBuild,
				Model:   "fixture",
			}
			_, err := loop.Run(context.Background(), PromptRunInput{
				SessionID: sess.ID,
				Session:   sess,
				History:   []api.Message{{Role: api.MessageRoleUser, Content: "read README.md"}},
				ProfileID: "explore_readonly",
				ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}},
			})
			if err == nil {
				t.Fatal("expected coordinator turn to fail on provider error envelope, got nil")
			}
			interrupted, ok := failure.AsProviderResponseInterrupted(err)
			if !ok {
				t.Fatalf("err = %T (%v), want *failure.ProviderResponseInterruptedError", err, err)
			}
			if interrupted.ProviderID != "openrouter-1" || interrupted.Model != "fixture" {
				t.Fatalf("interrupted = %+v, want openrouter-1/fixture", interrupted)
			}
			var streamErr *providerretry.ProviderStreamError
			if !errors.As(err, &streamErr) || streamErr.Code != tc.wantCode || streamErr.Message != tc.wantMessage {
				t.Fatalf("err = %v, want ProviderStreamError{Code:%q Message:%q}", err, tc.wantCode, tc.wantMessage)
			}
			if got := toolExecutions.Load(); got != 0 {
				t.Fatalf("tool executions = %d, want 0", got)
			}
			for _, msg := range appended {
				if msg.Role == api.MessageRoleTool {
					t.Fatalf("unexpected tool result message appended on failed turn: %+v", msg)
				}
				if len(msg.ToolCalls) > 0 {
					t.Fatalf("unexpected tool calls persisted on failed turn: %+v", msg)
				}
			}
			if tc.wantPartial {
				foundWithdrawn := false
				for _, msg := range appended {
					if msg.Role == api.MessageRoleAssistant && msg.DraftStatus == api.DraftStatusWithdrawn && msg.Content == "Checking file..." {
						foundWithdrawn = true
					}
				}
				if !foundWithdrawn {
					t.Fatalf("expected interrupted partial text to be archived as withdrawn draft, got %+v", appended)
				}
			}
		})
	}
}

type routeCapturingLLMClient struct {
	inner         modelcall.LLMClient
	routeProvider string
	generationID  string
	sawDoneErr    bool
}

func (c *routeCapturingLLMClient) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return c.inner.Complete(ctx, req)
}

func (c *routeCapturingLLMClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	in, err := c.inner.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	out := make(chan modelcall.StreamChunk, 16)
	go func() {
		defer close(out)
		for chunk := range in {
			if chunk.Done && chunk.Err != nil {
				c.sawDoneErr = true
				c.routeProvider = chunk.RouteProvider
				c.generationID = chunk.GenerationID
			}
			out <- chunk
		}
	}()
	return out, nil
}

func TestPromptLoopInterruptedSSEPreservesRouteAttributionAndBlocksToolExecution(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"gen-combined-1\",\"provider\":\"Morph\",\"choices\":[{\"delta\":{\"content\":\"Checking...\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"gen-combined-1\",\"provider\":\"Morph\",\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"README.md\\\"}\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"error\":{\"message\":\"upstream reset\",\"code\":503},\"finish_reason\":\"error\"}],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":8}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	provider := openaicompat.New("openrouter-1", server.URL, "test-key", []modelinfo.Entry{{ID: "fixture"}}).
		WithProfile(providerprofile.Openrouter())
	t.Cleanup(provider.CloseIdleConnections)

	capturing := &routeCapturingLLMClient{inner: provider}
	var toolExecutions atomic.Int32
	reg := toolstest.NewRegistry()
	_ = reg.Register("read", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		toolExecutions.Add(1)
		return "should-never-run", nil
	})

	var appended []api.Message
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
				return settings.DefaultSessionLimits(), nil
			},
			Tools:  reg,
			Policy: &recordingToolPolicy{},
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
		},
		Model: ModelDeps{LLM: capturing},
		Projection: ProjectionDeps{
			AppendMessages: func(_ context.Context, _ string, msgs ...api.Message) error {
				appended = append(appended, msgs...)
				return nil
			},
			UpdateMessage: func(_ context.Context, _, messageID string, msg api.Message) error {
				for i := range appended {
					if appended[i].ID == messageID {
						appended[i] = msg
						return nil
					}
				}
				return nil
			},
		},
	})

	sess := &api.Session{ID: "s-combined", Posture: api.SessionPostureBuild, Model: "fixture"}
	_, err := loop.Run(context.Background(), PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   []api.Message{{Role: api.MessageRoleUser, Content: "read README.md"}},
		ProfileID: "explore_readonly",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}},
	})
	if _, ok := failure.AsProviderResponseInterrupted(err); !ok {
		t.Fatalf("err = %T (%v), want *failure.ProviderResponseInterruptedError", err, err)
	}
	if toolExecutions.Load() != 0 {
		t.Fatalf("tool executions = %d, want 0", toolExecutions.Load())
	}
	if !capturing.sawDoneErr || capturing.routeProvider != "Morph" || capturing.generationID != "gen-combined-1" {
		t.Fatalf("route attribution lost on interrupted generation: sawDoneErr=%t route=(%q,%q)", capturing.sawDoneErr, capturing.routeProvider, capturing.generationID)
	}
}
