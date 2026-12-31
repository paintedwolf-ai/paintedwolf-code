package promptloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools/toolstest"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providers/ollama"
	"github.com/lycaon/lycaon/internal/llm/responserecovery"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCoordinatorLLMLoopProgressGuardedOnAllCoordinatorTurns(t *testing.T) {
	t.Parallel()

	userTurn := coordinatorLLMLoopProgress("coordinator", surface.SurfaceImplementDispatch, "Starting workers", false, 0, 8, false)
	if userTurn == nil || !userTurn.Guarded {
		t.Fatalf("user turn loop = %+v want guarded", userTurn)
	}
	if userTurn.HostTurn {
		t.Fatal("user turn must not set host_turn")
	}
	if userTurn.Iteration != 1 || userTurn.MaxIterations != 8 {
		t.Fatalf("iteration = %d/%d want 1/8 on every coordinator turn", userTurn.Iteration, userTurn.MaxIterations)
	}
	if userTurn.ProseFinish {
		t.Fatal("ordinary user turn must not set prose_finish")
	}

	hostTurn := coordinatorLLMLoopProgress("coordinator", surface.SurfaceImplementDispatch, "Starting workers", true, 2, 8, false)
	if hostTurn == nil || !hostTurn.Guarded {
		t.Fatalf("host turn loop = %+v want guarded", hostTurn)
	}
	if !hostTurn.HostTurn || hostTurn.Iteration != 3 || hostTurn.MaxIterations != 8 {
		t.Fatalf("host turn loop = %+v want host iteration 3/8", hostTurn)
	}

	closeout := coordinatorLLMLoopProgress("coordinator", surface.SurfaceImplementDispatch, "Starting workers", false, 6, 500, true)
	if closeout == nil || !closeout.ProseFinish {
		t.Fatalf("early closeout loop = %+v want prose_finish", closeout)
	}
	if closeout.Iteration != 7 || closeout.MaxIterations != 500 {
		t.Fatalf("early closeout iteration = %d/%d want 7/500", closeout.Iteration, closeout.MaxIterations)
	}

	if loop := coordinatorLLMLoopProgress("implementer", "", "", false, 0, 8, false); loop != nil {
		t.Fatalf("worker profile loop = %+v want nil", loop)
	}
}

const unparsedSyntaxError = `invalid character '\n' in string literal`

type unparsedRequestRecorder struct {
	modelcall.LLMClient
	requests []modelcall.CompletionRequest
}

func (r *unparsedRequestRecorder) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	r.requests = append(r.requests, req)
	return r.LLMClient.Stream(ctx, req)
}

// A native call Ollama's parser dropped as invalid JSON reaches the model as
// TOOL_CALL_UNPARSED feedback on the next request; nothing executes, and the
// third consecutive drop fails with the provider's original error.
func TestLoopRecoversOllamaDroppedToolCall(t *testing.T) {
	newPipeline := outputPolicyPipeline(t)
	catalog, err := llm.LoadProviderConfig()
	testutil.FailErr(t, "load provider catalog", err)
	rejections := catalog.ToolCallRejectionProfiles["ollama"]
	for _, tc := range []struct {
		name         string
		beforeOutput bool
		drops        int
		wantErr      bool
	}{
		{name: "after output", drops: 1},
		{name: "before output", beforeOutput: true, drops: 1},
		{name: "bounded", drops: responserecovery.MaxConsecutive},
		{name: "exhausted", drops: responserecovery.MaxConsecutive + 1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var served atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/chat" {
					http.NotFound(w, r)
					return
				}
				_, _ = io.Copy(io.Discard, r.Body)
				if int(served.Add(1)) <= tc.drops {
					if tc.beforeOutput {
						w.WriteHeader(http.StatusInternalServerError)
					} else {
						_, _ = io.WriteString(w, `{"message":{"content":"Writing the page."},"done":false}`+"\n")
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"error": unparsedSyntaxError})
					return
				}
				_, _ = io.WriteString(w, `{"message":{"content":"done"},"done":true,"done_reason":"stop","prompt_eval_count":5,"eval_count":1}`+"\n")
			}))
			defer srv.Close()

			reg := toolstest.NewRegistry()
			executed := 0
			testutil.FailErr(t, "register", reg.Register("read", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				executed++
				return "file-body", nil
			}))
			client := &unparsedRequestRecorder{LLMClient: ollama.New("desktop", srv.URL+"/v1", "", []modelinfo.Entry{{ID: "ministral-3:3b", ContextLength: 32768}}).WithToolCallRejections(rejections)}
			var drafts []string
			deps := PromptLoopDeps{
				Context: ContextDeps{Tools: reg, Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
					return settings.DefaultSessionLimits(), nil
				}, BuildMessages: func(_ context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
					return api.FilterPromptHistory(h), nil
				}},
				Model:    ModelDeps{LLM: client},
				Closeout: CloseoutDeps{EvaluateContentAnchor: outputPolicyEvaluator(t, newPipeline())},
				Projection: ProjectionDeps{
					AppendDraftVersion: func(_ context.Context, _, _, body, code string) (int, error) {
						if code == "TOOL_CALL_UNPARSED" {
							drafts = append(drafts, body)
						}
						return len(drafts), nil
					},
					AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
					UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
				},
			}
			sess := &api.Session{ID: t.Name(), Posture: api.SessionPostureBuild}
			result, err := NewPromptLoopForTest(deps).Run(t.Context(), PromptRunInput{SessionID: sess.ID, Session: sess, History: []api.Message{{Role: api.MessageRoleUser, Content: "Build a page"}}, ProfileID: "explore_readonly", ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}}})

			if executed != 0 {
				t.Fatalf("a dropped call executed %d times", executed)
			}
			if tc.wantErr {
				if _, typed := failure.AsProviderToolCallUnparsed(err); !typed || err.Error() != "ollama: "+unparsedSyntaxError {
					t.Fatalf("error = %v, want the provider's original error after the bound", err)
				}
			} else {
				testutil.FailErr(t, "run recovery", err)
				if result.LastAssistantContent != "done" {
					t.Fatalf("content = %q, want the repaired response", result.LastAssistantContent)
				}
			}
			if len(client.requests) != tc.drops+boolInt(!tc.wantErr) {
				t.Fatalf("requests = %d, want %d", len(client.requests), tc.drops+boolInt(!tc.wantErr))
			}
			for i, req := range client.requests {
				feedback := 0
				for _, msg := range req.Messages {
					if len(msg.ToolCalls) > 0 || msg.ToolResult != nil {
						t.Fatalf("request %d carries a tool call or result: %+v", i, msg)
					}
					if strings.Contains(msg.Content, "Code: TOOL_CALL_UNPARSED") {
						if len(msg.Content) > 1024 {
							t.Fatalf("parser feedback exceeds 1 KiB: %d bytes", len(msg.Content))
						}
						feedback++
						if msg.Role == api.MessageRoleAssistant {
							t.Fatalf("request %d feedback is not host repair copy: %+v", i, msg)
						}
					}
				}
				// A repeated drop supersedes the earlier host nudge.
				if feedback != min(i, 1) {
					t.Fatalf("request %d carries %d feedback messages, want %d", i, feedback, min(i, 1))
				}
			}
			wantDraft := "Writing the page."
			if tc.beforeOutput {
				wantDraft = ""
			}
			if len(drafts) != min(tc.drops, responserecovery.MaxConsecutive) {
				t.Fatalf("rejected drafts = %d, want %d", len(drafts), min(tc.drops, responserecovery.MaxConsecutive))
			}
			for _, body := range drafts {
				if body != wantDraft {
					t.Fatalf("rejected draft = %q, want the streamed prose %q", body, wantDraft)
				}
			}
		})
	}
}

// outputPolicyPipeline loads the stock policy; each call of the result returns a
// fresh pipeline with content.output enabled.
func outputPolicyPipeline(t *testing.T) func() *oar.GuardPipeline {
	t.Helper()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	root := testutil.CheckoutRoot(t)
	testutil.FailErr(t, "install anchors", anchorcatalog.InstallFile(filepath.Join(root, "lycaon/config/packs/painted-wolf/platform/host/anchors/catalog.yaml")))
	loader, err := oar.NewLoader(filepath.Join(root, "schemas"))
	testutil.FailErr(t, "loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "policy", err)
	return func() *oar.GuardPipeline {
		pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
		pipeline.EnableAnchor(oar.AnchorContentOutput)
		return pipeline
	}
}

func outputPolicyEvaluator(t *testing.T, pipeline *oar.GuardPipeline) func(context.Context, *api.Session, string, oar.ContentObservation, string, map[string]any) (*guidance.Refusal, bool) {
	return func(ctx context.Context, sess *api.Session, anchor string, observation oar.ContentObservation, _ string, _ map[string]any) (*guidance.Refusal, bool) {
		if anchor != oar.AnchorContentOutput {
			return nil, false
		}
		gc := oar.NewGuardContext()
		gc.Session.SessionID = sess.ID
		gc.SetContentObservation(observation)
		result, err := pipeline.EvaluateBlock(ctx, anchor, gc)
		testutil.FailErr(t, "output policy", err)
		if result.Decision == nil {
			return nil, false
		}
		decision := result.Decision
		body, err := guidance.RenderPolicyCopy(ctx, decision.Code.String(), string(decision.Effect), decision.Copy, decision.Data)
		testutil.FailErr(t, "render output policy", err)
		return guidance.NewRefusal(decision.Code, body).WithPolicyCopy(decision.Copy).WithDetails(decision.Data, nil), true
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Recovery needs the stock policy decision; a missing or different decision
// leaves the dropped call terminal.
func TestDroppedToolCallNeedsItsPolicyDecision(t *testing.T) {
	cause := &failure.ProviderToolCallUnparsedError{ProviderID: "desktop", Model: "m", Cause: io.ErrUnexpectedEOF}
	req := modelcall.CompletionRequest{Tools: []tools.ToolMeta{{Name: "read"}}}
	other := guidance.NewRefusal(policycode.ToolArgsInvalid, "withheld")
	for _, tc := range []struct {
		decision *guidance.Refusal
		want     error
	}{{nil, cause}, {other, other}} {
		turn := &modelTurn{Closeout: &turnCloseout{Deps: CloseoutDeps{EvaluateContentAnchor: func(context.Context, *api.Session, string, oar.ContentObservation, string, map[string]any) (*guidance.Refusal, bool) {
			return tc.decision, tc.decision != nil
		}}}}
		st := &promptLoopTurnState{}
		got, err := turn.recoverRejectedResponse(t.Context(), &api.Session{ID: "s"}, st, req, nil, &modelcall.Completion{Content: "partial"}, cause, 1)
		if got != nil || !errors.Is(err, tc.want) || st.output.rejection != nil || st.output.recovery.Consecutive() != 0 {
			t.Fatalf("decision %v: recovered=%v err=%v state=%+v", tc.decision, got, err, st.output)
		}
	}
}

func TestPolicyBindingUsesTheFinalFittedRequest(t *testing.T) {
	var delivered []api.Message
	prepared := false
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: registryTestPolicy{metas: []tools.ToolMeta{{Name: "command"}}},
			BuildMessages: func(_ context.Context, _ *api.Session, rows []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return append([]api.Message{{ID: "candidate-policy", Role: api.MessageRoleSystem, Content: "candidate"}}, rows...), nil
			},
			ContextSurfaceDeps: ContextSurfaceDeps{
				PrepareAgentPolicy: func(_ context.Context, _ *api.Session, messages []api.Message) (tools.AgentPolicyBinding, error) {
					if len(messages) == 0 || messages[0].ID != "candidate-policy" {
						t.Fatal("policy candidates were not captured before fitting")
					}
					prepared = true
					return func(final []api.Message) tools.AgentPolicyCheck {
						delivered = append([]api.Message(nil), final...)
						return func(context.Context, []agentpolicy.Target) error { return nil }
					}, nil
				},
			},
		},
		Model: ModelDeps{FitRequest: func(_ context.Context, _ *api.Session, _ []api.Message, request modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
			if !prepared {
				t.Fatal("request fitting started before policy binding preparation")
			}
			request.Messages = []api.Message{{ID: "fitted-policy", Role: api.MessageRoleSystem, Content: "fitted"}}
			return request, nil
		}},
	})
	sess := &api.Session{ID: "policy-request", AgentType: prompts.CoordinatorProfileID, Posture: api.SessionPostureBuild}
	state := &promptLoopTurnState{}
	request, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, []api.Message{{Role: api.MessageRoleUser, Content: "inspect"}}, prompts.CoordinatorProfileID, 0, 20, false, state)
	testutil.FailErr(t, "build policy request", err)
	if len(delivered) != 1 || delivered[0].ID != "fitted-policy" || delivered[0].Content != request.Req.Messages[0].Content || state.output.policyCheck == nil {
		t.Fatalf("delivered policy = %+v", delivered)
	}
}

type selectedProviderClient struct {
	modelcall.LLMClient
	providerID   string
	model        string
	think        modelcall.ThinkLevel
	catalogRules *providerprofile.CatalogRules
}

func (c *selectedProviderClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	req.Model = c.model
	req.Think = c.think
	if c.catalogRules != nil {
		req.CatalogRules = c.catalogRules
	}
	ch, err := c.LLMClient.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	out := make(chan modelcall.StreamChunk)
	go func() {
		defer close(out)
		for chunk := range ch {
			chunk.ProviderID = c.providerID
			chunk.Model = c.model
			if !modelcall.SendChunk(ctx, out, chunk) {
				modelcall.DrainStream(ch)
				return
			}
		}
	}()
	return out, nil
}

func TestLoopAnthropicOmittedThinkingMultiTurnToolContinuation(t *testing.T) {
	catalog, err := llm.LoadProviderConfig()
	testutil.FailErr(t, "load provider catalog", err)
	rules := providerprofile.NewCatalogRules(nil, catalog.ModelThinking, catalog.ModelCutoff, catalog.ModelPromptCache)

	var turnCount atomic.Int32
	var sawReplayedThinking atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		var payload struct {
			Messages []struct {
				Role    string            `json:"role"`
				Content []json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		testutil.FailErr(t, "decode request", json.NewDecoder(r.Body).Decode(&payload))
		for mIdx, msg := range payload.Messages {
			for bIdx, rawBlock := range msg.Content {
				var fields map[string]json.RawMessage
				testutil.FailErr(t, "decode block", json.Unmarshal(rawBlock, &fields))
				var blockType string
				_ = json.Unmarshal(fields["type"], &blockType)
				if blockType == "thinking" {
					rawThinking, ok := fields["thinking"]
					if !ok {
						w.WriteHeader(http.StatusBadRequest)
						_ = json.NewEncoder(w).Encode(map[string]any{
							"type": "error",
							"error": map[string]any{
								"type":    "invalid_request_error",
								"message": "messages.1.content.0.thinking.thinking: Field required",
								"msg_idx": mIdx,
								"blk_idx": bIdx,
							},
						})
						return
					}
					var thinkingText, sig string
					_ = json.Unmarshal(rawThinking, &thinkingText)
					_ = json.Unmarshal(fields["signature"], &sig)
					if thinkingText == "" && sig == "sig-omitted-turn-1" {
						sawReplayedThinking.Store(true)
					}
				}
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if turnCount.Add(1) == 1 {
			_, _ = io.WriteString(w, strings.Join([]string{
				`data: {"type":"message_start","message":{"usage":{"input_tokens":12}}}`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-omitted-turn-1"}}`,
				`data: {"type":"content_block_stop","index":0}`,
				`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"read"}}`,
				`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"README.md\"}"}}`,
				`data: {"type":"content_block_stop","index":1}`,
				`data: {"type":"message_delta","usage":{"output_tokens":6}}`,
				`data: {"type":"message_stop"}`,
				"",
			}, "\n\n"))
			return
		}
		_, _ = io.WriteString(w, strings.Join([]string{
			`data: {"type":"message_start","message":{"usage":{"input_tokens":20}}}`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-omitted-turn-2"}}`,
			`data: {"type":"content_block_stop","index":0}`,
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"completed after omitted thinking"}}`,
			`data: {"type":"content_block_stop","index":1}`,
			`data: {"type":"message_delta","usage":{"output_tokens":8}}`,
			`data: {"type":"message_stop"}`,
			"",
		}, "\n\n"))
	}))
	defer srv.Close()

	reg := toolstest.NewRegistry()
	executed := 0
	testutil.FailErr(t, "register", reg.Register("read", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		executed++
		return "readme-contents", nil
	}))
	provider := &selectedProviderClient{
		LLMClient: anthropic.New("anthropic", srv.URL+"/v1", "test-key", []modelinfo.Entry{{
			ID:            "claude-opus-4-7",
			ContextLength: 200000,
			MaxTokens:     16384,
			ThinkStyle:    string(modelinfo.ThinkStyleAdaptive),
		}}),
		providerID:   "anthropic",
		model:        "claude-opus-4-7",
		think:        modelcall.ThinkHigh,
		catalogRules: rules,
	}
	deps := PromptLoopDeps{
		Context: ContextDeps{
			Tools: reg,
			Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
				return settings.DefaultSessionLimits(), nil
			},
			BuildMessages: func(_ context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return h, nil
			},
		},
		Model: ModelDeps{LLM: provider},
		Projection: ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
			UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
		},
	}
	sess := &api.Session{ID: t.Name(), Posture: api.SessionPostureBuild}
	result, err := NewPromptLoopForTest(deps).Run(t.Context(), PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   []api.Message{{Role: api.MessageRoleUser, Content: "Read README"}},
		ProfileID: "explore_readonly",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}},
	})
	testutil.FailErr(t, "run multi-turn anthropic loop", err)
	if executed != 1 || turnCount.Load() != 2 || !sawReplayedThinking.Load() || result.LastAssistantContent != "completed after omitted thinking" {
		t.Fatalf("executed=%d turns=%d replayed=%v content=%q", executed, turnCount.Load(), sawReplayedThinking.Load(), result.LastAssistantContent)
	}
}

func TestRequestPolicyRequiresStateOnlyForApplicableBinding(t *testing.T) {
	for _, mode := range []string{"absent", "no applicable policy", "applicable policy"} {
		for _, hasState := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/state=%t", mode, hasState), func(t *testing.T) {
				var prepare func(context.Context, *api.Session, []api.Message) (tools.AgentPolicyBinding, error)
				bound := false
				if mode != "absent" {
					prepare = func(context.Context, *api.Session, []api.Message) (tools.AgentPolicyBinding, error) {
						if mode == "no applicable policy" {
							return nil, nil
						}
						return func([]api.Message) tools.AgentPolicyCheck {
							bound = true
							return func(context.Context, []agentpolicy.Target) error { return nil }
						}, nil
					}
				}
				loop := NewPromptLoopForTest(PromptLoopDeps{Context: ContextDeps{
					BuildMessages: func(_ context.Context, _ *api.Session, rows []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
						return rows, nil
					},
					ContextSurfaceDeps: ContextSurfaceDeps{PrepareAgentPolicy: prepare},
				}})
				var state *promptLoopTurnState
				if hasState {
					state = &promptLoopTurnState{}
				}
				sess := &api.Session{ID: "policy-state", AgentType: prompts.CoordinatorProfileID}
				_, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, nil, prompts.CoordinatorProfileID, 0, 20, false, state)
				wantError := mode == "applicable policy" && !hasState
				if (err != nil) != wantError || bound != (mode == "applicable policy" && hasState) {
					t.Fatalf("policy state: err=%v bound=%t", err, bound)
				}
			})
		}
	}
}
