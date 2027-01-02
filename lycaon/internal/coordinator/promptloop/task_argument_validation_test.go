package promptloop_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestArgumentValidationPrecedesGuard(t *testing.T) {
	cases := []struct {
		name  string
		call  api.ToolCall
		code  string
		field string
		guard bool
		owner bool
	}{
		{name: "fields swallowed by a string object", call: api.ToolCall{Args: map[string]any{
			"command":          "./report",
			"terminal_capture": `{"caption":"Report"}, "cwd":"tools", "until_complete":true}`,
		}}, code: "TOOL_ARGS_INVALID", field: "terminal_capture"},
		{name: "malformed transport", call: api.ToolCall{ArgsMalformed: true}, code: "TOOL_ARGS_MALFORMED"},
		{name: "truncated transport", call: api.ToolCall{ArgsTruncated: true}, code: "TOOL_ARGS_TRUNCATED"},
		{name: "valid shape still meets the guard", call: api.ToolCall{Args: map[string]any{"command": "wait"}}, code: "WAIT_HIDDEN_TEXT", guard: true},
		{name: "corrected call", call: api.ToolCall{Args: map[string]any{"command": "./report"}}, guard: true, owner: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.call.ID, tc.call.Name = "call", "command"
			settlement, guarded, ran := runArgumentCall(t, tc.call)
			if guarded != tc.guard || ran != tc.owner {
				t.Fatalf("guard=%v owner=%v; want guard=%v owner=%v", guarded, ran, tc.guard, tc.owner)
			}
			if tc.code == "" {
				if settlement.Status != api.InvocationStatusCompleted {
					t.Fatalf("corrected call status = %s", settlement.Status)
				}
				return
			}
			if settlement.Status != api.InvocationStatusRejected || settlement.Invoked || settlement.Failure == nil || settlement.Failure.Code != tc.code {
				t.Fatalf("rejection receipt = %+v; want %s before owner invocation", settlement, tc.code)
			}
			if tc.field != "" {
				// The object's text closed, then carried the call's other fields.
				details := settlement.Failure.Details
				trailing, _ := details["json_trailing_members"].([]string)
				if details["field"] != tc.field || details["json_malformed"] != true || !slices.Equal(trailing, []string{"cwd", "until_complete"}) {
					t.Fatalf("diagnostic did not name the members after the early close: %v", details)
				}
			}
		})
	}
}

func runArgumentCall(t *testing.T, call api.ToolCall) (invocation.Settlement, bool, bool) {
	t.Helper()
	guarded, ran := false, false
	cfg, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load command schema", err)
	meta, ok := cfg.ToolMeta("command")
	if !ok {
		t.Fatal("command schema missing")
	}
	reg := toolstest.NewRegistry()
	testutil.FailErr(t, "register command", reg.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		ran = true
		return "done", nil
	}))
	def, _ := reg.Definition("command")
	def.Meta.ArgsSchema = meta.ArgsSchema
	testutil.FailErr(t, "publish command schema", reg.RegisterDefinition(def))
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	rec := newRecordingRecorder()
	deps := promptloop.StoreDeps(sessionStore)
	deps.Context.LoadedTools = workersLoaded
	deps.Context.Tools, deps.Tools.Invocations = reg, rec
	deps.Context.Limits = loopTestLimits(2)
	deps.Model.LLM = &sequentialLLMClient{completions: []*modelcall.Completion{{ToolCalls: []api.ToolCall{call}}, {Content: "Done"}}}
	deps.Tools.BeforeToolRun = func(_ context.Context, _ *api.Session, _ []api.Message, _ string, args map[string]any) (string, bool, error) {
		guarded = true
		if args["command"] == "wait" {
			return "", false, guidance.NewRefusal(policycode.WaitHiddenText, "unpublished text")
		}
		return "", false, nil
	}
	_, err = promptloop.NewPromptLoopForTest(deps).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess, History: userHistory("Build an app"), ProfileID: "coordinator",
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID},
		},
	})
	testutil.FailErr(t, "run call", err)
	_, settlement := rec.only(t)
	return settlement, guarded, ran
}
