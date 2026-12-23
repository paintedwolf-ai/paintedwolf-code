package promptloop_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providers/ollama"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/session/loopguard"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestLoopRuleRejectAppendsToolMessage(t *testing.T) {
	client := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern: ".*",
		ToolCalls: []llm.MockToolCall{{
			ID:   "tc1",
			Name: "read",
			Args: map[string]any{"path": "x"},
		}},
	}}})
	store := storetest.New(t, testdbseed.DefaultProjectID)
	deps := promptloop.StoreDeps(store)
	deps.Model.LLM = client
	deps.Context.Policy = denyToolPolicy{}
	loop := promptloop.NewPromptLoopForTest(deps)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	_, err = loop.Run(ctx, promptloop.PromptRunInput{SessionID: sess.ID, Session: sess, History: userHistory("go"), ProfileID: "explore_readonly"})
	testutil.FailErr(t, "loop.Run failed", err)
	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)
	if len(msgs) < 2 || msgs[1].Role != api.MessageRoleTool {
		t.Fatalf("expected tool reject message, got %+v", msgs)
	}
}

func TestPromptLoop_SpecDenyToolMessageShape(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	formatter := guidance.NewToolRejectFormatter(guidance.NewFeedbackDeduper())
	policy := toolpolicy.NewEngine(toolpolicy.EngineDeps{
		Rules: richDenyRules{out: &rules.RuleOutcome{
			Allowed:           false,
			Code:              policycode.SpecPostureDelegationForbidden,
			RejectCode:        policycode.SpecPostureDelegationForbidden,
			PhaseRequired:     "1",
			PhaseRequiredName: "Research depth (stub plan file)",
			MinRequired:       "complete the plan workflow before delegation tools",
		}},
		RejectFormatter: formatter,
		BlockPlane:      phaseTestBlockPlane(t),
	})
	client := &sequentialLLMClient{completions: []*modelcall.Completion{
		{ToolCalls: []api.ToolCall{{
			ID:   "tc1",
			Name: "task",
			Args: map[string]any{},
		}}},
		{Content: "Plan workflow continues."},
	}}
	store := storetest.New(t, testdbseed.DefaultProjectID)
	deps := promptloop.StoreDeps(store)
	deps.Model.LLM = client
	deps.Context.Policy = listedEvaluatingPolicy{
		metas:     []tools.ToolMeta{{Name: "task", ArgsSchema: map[string]any{"type": "object"}}},
		evaluator: policy,
	}
	deps.Context.CoordinatorFrame = staticCoordinatorContext{run: api.CoordinatorRunContext{
		WorkflowID: "plan", CurrentPhase: "execute", PhaseCoordinatorSurface: "plan_execute",
	}}
	loop := promptloop.NewPromptLoopForTest(deps)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureSpec}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	sess.WorkspacePath = t.TempDir()
	_, err = loop.Run(ctx, promptloop.PromptRunInput{SessionID: sess.ID, Session: sess, History: userHistory("go"), ProfileID: "coordinator"})
	testutil.FailErr(t, "loop.Run failed", err)
	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)
	var got string
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleTool && msg.ToolResult != nil &&
			msg.ToolResult.ToolCallID == "tc1" && msg.ToolResult.Outcome == api.ToolResultOutcomeRejected &&
			strings.Contains(msg.Content, "SPEC_POSTURE_DELEGATION_FORBIDDEN") {
			got = msg.Content
			break
		}
	}
	if got == "" {
		t.Fatalf("expected paired spec posture rejection, got %+v", msgs)
	}
	for _, want := range []string{"Tool: task", "Blocked at: Phase 1 — Research depth (stub plan file)", "Progress:", "Code: SPEC_POSTURE_DELEGATION_FORBIDDEN"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

func TestLoopDoomLoopRejectKeepsCallResultPair(t *testing.T) {
	guard := loopguard.NewMemoryDoomLoopGuard()
	ctx := context.Background()
	args := map[string]any{"path": "README.md"}
	store := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	for i := 0; i < loopguard.DoomLoopMaxAttempts; i++ {
		_ = guard.RecordAttempt(ctx, sess.ID, uuid.NewString(), "read", args, nil, false)
	}
	client := &sequentialLLMClient{completions: []*modelcall.Completion{
		{ToolCalls: []api.ToolCall{{ID: "tc1", Name: "read", Args: args}}},
		{Content: "Trying a different path."},
	}}
	fmttr := guidance.NewStaticRejectFormatter(&guidance.HintConfig{
		HintCodes: map[string]guidance.HintEntry{
			"DOOM_LOOP_REPEAT": {Message: "blocked repeat"},
		},
	})
	deps := promptloop.StoreDeps(store)
	deps.Model.LLM = client
	deps.Context.Tools = toolstest.NewRegistry()
	deps.Context.Policy = &recordingToolPolicy{}
	deps.Nudges.DoomLoop = guard
	deps.Closeout.RejectFmt = fmttr
	deps.Nudges.FormatDoomLoopReject = func(_ context.Context, _, tool string, _ map[string]any, count int, repeatedCode string) (*guidance.Refusal, error) {
		data := map[string]any{"count": count, "tool": tool}
		if repeatedCode != "" {
			data["code"] = repeatedCode
		}
		block, err := fmttr.Format("DOOM_LOOP_REPEAT", data)
		if err != nil {
			return nil, err
		}
		return guidance.NewRefusal(policycode.DoomLoopRepeat, block), nil
	}
	loop := promptloop.NewPromptLoopForTest(deps)
	_, err = loop.Run(ctx, promptloop.PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   userHistory("go"),
		ProfileID: "coordinator",
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID},
		},
	})
	testutil.FailErr(t, "loop.Run failed", err)
	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)

	var paired bool
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleTool && msg.ToolResult != nil && msg.ToolResult.ToolCallID == "tc1" &&
			msg.ToolResult.Outcome == api.ToolResultOutcomeRejected && strings.Contains(msg.Content, "DOOM_LOOP_REPEAT") {
			paired = true
		}
	}
	if !paired {
		t.Fatalf("expected paired doom loop rejection, got %+v", msgs)
	}

}

func TestLoopTruncatesLargeToolResult(t *testing.T) {
	limits := settings.DefaultSessionLimits()
	limits.MaxToolResultBytes = 512
	store := storetest.New(t, testdbseed.DefaultProjectID)
	reg := toolstest.NewRegistry()
	_ = reg.Register("command", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		return strings.Repeat("x", 2000), nil
	})
	client := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{Pattern: ".*", ToolCalls: []llm.MockToolCall{{ID: "tc1", Name: "command", Args: map[string]any{"command": "cat x"}}}},
		{Pattern: ".*", Text: "done"},
	}})
	deps := promptloop.StoreDeps(store)
	deps.Context.Limits = func(context.Context, *api.Session) settings.SessionLimits { return limits }
	deps.Context.LoadedTools = workersLoaded
	deps.Model.LLM = client
	deps.Context.Tools = reg
	deps.Context.CoordinatorFrame = investigateCoordinatorContext()
	deps.Context.Policy = &recordingToolPolicy{}
	loop := promptloop.NewPromptLoopForTest(deps)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	if _, err := loop.Run(ctx, promptloop.PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   userHistory("go"),
		ProfileID: "coordinator",
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID},
		},
	}); err != nil {
		testutil.FailErr(t, "loop.Run failed", err)
	}
	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)
	foundToolResult := false
	for _, msg := range msgs {
		if msg.Role != api.MessageRoleTool {
			continue
		}
		foundToolResult = true
		if !strings.Contains(msg.Content, "truncated") || len(msg.Content) > limits.MaxToolResultBytes {
			t.Fatalf("tool result not truncated within cap %d: len=%d content=%q", limits.MaxToolResultBytes, len(msg.Content), msg.Content)
		}
	}
	if !foundToolResult {
		t.Fatal("expected read tool result")
	}
}

func TestLoopRejectsUnofferedToolCalls(t *testing.T) {
	for _, withRead := range []bool{false, true} {
		t.Run(fmt.Sprint(withRead), func(t *testing.T) {
			readCalls := 0
			progressCalls := 0
			client := &sequentialLLMClient{completions: []*modelcall.Completion{
				{ToolCalls: []api.ToolCall{
					{ID: "tc1", Name: "read", Args: map[string]any{"path": "x.go"}},
					{ID: "tc2", Name: "update_progress", Args: map[string]any{"replace": []any{map[string]any{"label": "x"}}}},
				}},
				{Content: "done"},
			}}
			if !withRead {
				client.completions[0].ToolCalls = client.completions[0].ToolCalls[1:]
			}
			sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
			ctx := context.Background()
			sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			sess.ParentSessionID = "parent-1"
			sess.AgentType = orchestration.ProfileImplementer
			reg := toolstest.NewRegistry()
			_ = reg.Register("read", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
				readCalls++
				return "ok", nil
			})
			_ = reg.Register("update_progress", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
				progressCalls++
				return `{"status":"updated"}`, nil
			})
			deps := promptloop.StoreDeps(sessionStore)
			deps.Model.LLM = client
			deps.Context.Policy = &fixedToolPolicy{metas: []tools.ToolMeta{{Name: "read"}}}
			deps.Context.Tools = reg
			loop := promptloop.NewPromptLoopForTest(deps)
			result, err := loop.Run(ctx, promptloop.PromptRunInput{
				SessionID: sess.ID,
				Session:   sess,
				History:   userHistory("implement"),
				ProfileID: "implementer",
				ToolCtx: tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: sess.ID,
						Agent: "implementer"},
				},
			})
			testutil.FailErr(t, "loop.Run failed", err)
			if (readCalls == 1) != withRead {
				t.Fatalf("read calls = %d withRead=%v", readCalls, withRead)
			}
			if progressCalls != 0 {
				t.Fatalf("unoffered update_progress ran %d times", progressCalls)
			}
			if result.LastAssistantContent != "done" {
				t.Fatalf("content = %q want done", result.LastAssistantContent)
			}
			if len(client.requests) != 2 {
				t.Fatalf("requests = %d, want rejection followed by recovery", len(client.requests))
			}
			seenReject := false
			for _, msg := range client.requests[1].Messages {
				if msg.ToolResult != nil && msg.ToolResult.ToolCallID == "tc2" &&
					msg.ToolResult.Outcome == api.ToolResultOutcomeRejected && slices.Contains(msg.ToolResult.Codes, "TOOL_NOT_OFFERED") {
					seenReject = true
				}
			}
			if !seenReject {
				t.Fatal("next model request lost the unoffered call's structured rejection")
			}
		})
	}
}

type recordingLLM struct {
	modelcall.LLMClient
	requests []modelcall.CompletionRequest
}

func (r *recordingLLM) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	r.requests = append(r.requests, req)
	return r.LLMClient.Stream(ctx, req)
}

// Ollama's parser rejection of an unoffered name reaches the model as the
// host's TOOL_NOT_OFFERED refusal and never runs the named tool.
func TestLoopRefusesOllamaUnofferedToolRejection(t *testing.T) {
	for _, beforeOutput := range []bool{false, true} {
		t.Run(map[bool]string{false: "after output", true: "before output"}[beforeOutput], func(t *testing.T) {
			var turns atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/chat" {
					http.NotFound(w, r)
					return
				}
				_, _ = io.Copy(io.Discard, r.Body)
				if turns.Add(1) == 1 {
					if beforeOutput {
						w.WriteHeader(http.StatusInternalServerError)
					} else {
						_, _ = io.WriteString(w, `{"message":{"content":"Editing the file."},"done":false}`+"\n")
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"error": "tool 'edit' not found"})
					return
				}
				_, _ = io.WriteString(w, `{"message":{"content":"done"},"done":true,"done_reason":"stop","prompt_eval_count":5,"eval_count":1}`+"\n")
			}))
			defer srv.Close()

			editCalls := 0
			reg := toolstest.NewRegistry()
			_ = reg.Register("read", func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "ok", nil })
			_ = reg.Register("edit", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				editCalls++
				return "edited", nil
			})
			sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
			ctx := context.Background()
			sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			sess.ParentSessionID = "parent-1"
			sess.AgentType = orchestration.ProfileImplementer
			catalog, err := llm.LoadProviderConfig()
			testutil.FailErr(t, "load provider catalog", err)
			client := &recordingLLM{LLMClient: ollama.New("desktop", srv.URL+"/v1", "", []modelinfo.Entry{{ID: "ministral-3:3b", ContextLength: 32768}}).WithToolCallRejections(catalog.ToolCallRejectionProfiles["ollama"])}
			deps := promptloop.StoreDeps(sessionStore)
			deps.Model.LLM = client
			deps.Context.Policy = &fixedToolPolicy{metas: []tools.ToolMeta{{Name: "read"}}}
			deps.Context.Tools = reg
			result, err := promptloop.NewPromptLoopForTest(deps).Run(ctx, promptloop.PromptRunInput{
				SessionID: sess.ID,
				Session:   sess,
				History:   userHistory("give me the gist"),
				ProfileID: "implementer",
				ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: "implementer"}},
			})
			testutil.FailErr(t, "loop.Run failed", err)
			if editCalls != 0 {
				t.Fatalf("unoffered edit ran %d times", editCalls)
			}
			if result.LastAssistantContent != "done" || len(client.requests) != 2 {
				t.Fatalf("content = %q after %d requests, want recovery on the next request", result.LastAssistantContent, len(client.requests))
			}
			if slices.ContainsFunc(client.requests[0].Tools, func(m tools.ToolMeta) bool { return m.Name == "edit" }) {
				t.Fatal("fixture offered edit")
			}
			var editCallID string
			refused := false
			for _, msg := range client.requests[1].Messages {
				for _, call := range msg.ToolCalls {
					if call.Name == "edit" {
						editCallID = call.ID
					}
				}
				if msg.ToolResult != nil && editCallID != "" && msg.ToolResult.ToolCallID == editCallID &&
					msg.ToolResult.Outcome == api.ToolResultOutcomeRejected && slices.Contains(msg.ToolResult.Codes, "TOOL_NOT_OFFERED") {
					refused = true
				}
			}
			if !refused {
				t.Fatal("next model request lacks the TOOL_NOT_OFFERED refusal for the edit call")
			}
		})
	}
}
