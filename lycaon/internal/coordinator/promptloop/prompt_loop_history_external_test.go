package promptloop_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestLoopProseFinishInputOmitsToolsOnFirstTurn(t *testing.T) {
	readCalls := 0
	client := &sequentialLLMClient{completions: []*modelcall.Completion{
		{ToolCalls: []api.ToolCall{{ID: "tc1", Name: "read", Args: map[string]any{"path": "x.go"}}},
			Content: `{"leg_status":"complete","brief":"done"}`},
	}}
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	ctx := context.Background()
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	sess.ParentSessionID = "parent-1"
	sess.AgentType = orchestration.ProfileImplementer
	reg := toolstest.NewRegistry()
	testutil.FailErr(t, "register read", reg.Register("read", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		readCalls++
		return "ok", nil
	}))
	deps := promptloop.StoreDeps(sessionStore)
	deps.Model.LLM = client
	deps.Context.Policy = &fixedToolPolicy{metas: []tools.ToolMeta{{Name: "read"}}}
	deps.Context.Tools = reg
	loop := promptloop.NewPromptLoopForTest(deps)
	result, err := loop.Run(ctx, promptloop.PromptRunInput{
		SessionID:   sess.ID,
		Session:     sess,
		History:     userHistory("closeout"),
		ProfileID:   "implementer",
		ProseFinish: true,
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID,
				Agent: "implementer"},
		},
	})
	testutil.FailErr(t, "loop.Run failed", err)
	if len(client.requests) != 1 || len(client.requests[0].Tools) != 1 || client.requests[0].Tools[0].Name != "complete_leg" {
		t.Fatalf("request tools = %+v, want exactly [complete_leg]", client.requests)
	}
	if readCalls != 0 {
		t.Fatalf("prose-finish turn executed %d read calls", readCalls)
	}
	if !strings.Contains(result.LastAssistantContent, `"leg_status"`) {
		t.Fatalf("content = %q want closeout JSON", result.LastAssistantContent)
	}
}

func TestLoopRespectsMaxIterations(t *testing.T) {
	client := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern: ".*",
		ToolCalls: []llm.MockToolCall{{
			ID:   "tc1",
			Name: "read",
			Args: map[string]any{"path": "x"},
		}},
	}}})
	store := storetest.New(t, testdbseed.DefaultProjectID)
	limits := settings.DefaultSessionLimits()
	limits.MaxIterations = 2
	deps := promptloop.StoreDeps(store)
	deps.Context.Limits = func(context.Context, *api.Session) settings.SessionLimits {
		return limits
	}
	deps.Model.LLM = client
	deps.Context.Tools = toolstest.NewRegistry()
	deps.Context.Policy = &recordingToolPolicy{}
	loop := promptloop.NewPromptLoopForTest(deps)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	_, err = loop.Run(ctx, promptloop.PromptRunInput{SessionID: sess.ID, Session: sess, History: userHistory("go"), ProfileID: "explore_readonly", ToolCtx: tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID},
	}})
	testutil.FailErr(t, "loop.Run failed", err)
	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)
	var assistants int
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleAssistant {
			assistants++
		}
	}
	if assistants != limits.MaxIterations {
		t.Fatalf("assistant messages = %d want %d (one draft slot per model turn; a committed step keeps its row)", assistants, limits.MaxIterations)
	}
}
