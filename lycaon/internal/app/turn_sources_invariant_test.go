package app

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/decide/decidetest"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestBuildScreensWorkflowRequestAndTurnReceiptBeforeStorage(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the production workflow and session graph")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-private-turn")
	app, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "build private turn sources", err)
	t.Cleanup(func() { _ = app.Close() })
	testdbseed.InsertProjectRoot(t, app.DB, testdbseed.DefaultProjectID, t.TempDir())
	sess, err := app.Sessions.Store.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: wire.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create private turn session", err)

	const token = "ghp_Kg5FiiXSE4tj3gDONnze6GMypjsxsCu09Aq3"
	const public = "Keep the public instruction"
	catalog, err := turnload.LoadCatalog()
	testutil.FailErr(t, "load turn catalog", err)
	// The raw token straddles the ranking budget, where a truncated token would evade the full-token detector.
	request := public + strings.Repeat("!", catalog.State.UserTextChars-len(public)-9) + " " + token
	prepared, _, handled, err := app.Workflows.Manager.Requests.PrepareUserRequest(t.Context(), sess.ID, request)
	testutil.FailErr(t, "prepare workflow request", err)
	if handled || prepared != request {
		t.Fatal("preparing the workflow lost the live user input")
	}
	openingID := openTurnForLoading(t, app, sess, prepared)

	var workflowRequest, turnUser string
	testutil.FailErr(t, "read stored workflow request", app.DB.QueryRowContext(t.Context(), "SELECT json_extract(vars_json, '$.workflow_request.text') FROM workflow_runs WHERE session_id = ? AND json_type(vars_json, '$.workflow_request.text') = 'text'", sess.ID).Scan(&workflowRequest))
	testutil.FailErr(t, "read stored turn receipt", app.DB.QueryRowContext(t.Context(), "SELECT json_extract(state_json, '$.user') FROM turn_load_receipts WHERE session_id = ? AND trigger = 'turn' AND opening_message_id = ?", sess.ID, openingID).Scan(&turnUser))
	for _, persisted := range []string{workflowRequest, turnUser} {
		if !strings.HasPrefix(persisted, public) || strings.Contains(persisted, token[:8]) {
			t.Fatal("the durable copy lost the public text or retained credential bytes")
		}
	}
}

func TestBuildRegisteredTurnToolsUseSessionLoading(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the production tool and session graph")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-turn-sources")
	app, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "build turn sources", err)
	t.Cleanup(func() { _ = app.Close() })
	testdbseed.InsertProjectRoot(t, app.DB, testdbseed.DefaultProjectID, t.TempDir())
	sess, err := app.Sessions.Store.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: wire.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create turn source session", err)
	decider := &decidetest.Fake{}
	app.Sessions.Manager.Coordinator.Loading.SetDecider(decider)
	openingID := openTurnForLoading(t, app, sess, "inspect fixture diagnostics")

	for _, route := range []struct{ tool, trigger string }{
		{"request_tools", store.TurnLoadTriggerRequest},
		{"skills_read", store.TurnLoadTriggerLookup},
	} {
		t.Run(route.tool, func(t *testing.T) {
			callID := uuid.NewString()
			toolContext := tools.ToolContext{Identity: tools.InvocationIdentity{
				SessionID: sess.ID, ProjectID: sess.ProjectID, Agent: prompts.CoordinatorProfileID, ToolCallID: callID,
			}, Turn: tools.InvocationTurn{
				TurnSurfaceID: loadingTestSurface,
				TurnToolPlan:  toolsurface.Compile([]string{"request_tools", "skills_read"}, []string{"read", "command"}),
			}}
			_, err := app.ToolRegistry.Run(t.Context(), route.tool, map[string]any{"need": "inspect fixture diagnostics"}, toolContext)
			if err != nil && toolrejection.AsToolReject(err) == nil {
				testutil.FailErr(t, "run registered turn tool", err)
			}
			receipt, found, err := store.NewSQL(app.DB).Turns.LatestTurnLoadReceipt(t.Context(), sess.ID)
			testutil.FailErr(t, "read durable turn receipt", err)
			if !found || receipt.OpeningMessageID != openingID || receipt.Trigger != route.trigger || receipt.ToolCallID != callID {
				t.Fatalf("registered %s bypassed session loading: receipt=%+v, found=%v", route.tool, receipt, found)
			}
			if route.tool == "request_tools" && (len(decider.Ranks) == 0 || receipt.Engine == "") {
				t.Fatal("registered request_tools bypassed the session decision engine")
			}
		})
	}
}

const loadingTestSurface = "implement_investigate"

func openTurnForLoading(t *testing.T, app *ServeApp, sess *wire.Session, text string) string {
	t.Helper()
	msg := wire.Message{ID: uuid.NewString(), Role: wire.MessageRoleUser, Origin: wire.MessageOriginUser, Content: text}
	testutil.FailErr(t, "append opening", store.NewSQL(app.DB).Transcript.AppendMessages(t.Context(), sess.ID, msg))
	rows := []wire.Message{msg}
	loading := app.Sessions.Manager.Coordinator.Loading
	decision, err := loading.Begin(t.Context(), sess, promptinput.Input{TurnKind: turnkind.User, Text: text}, rows, rows, loadingTestSurface, prompts.CoordinatorProfileID, msg.ID)
	testutil.FailErr(t, "begin turn load", err)
	if decision == nil {
		t.Fatal("expected a turn-load decision")
	}
	loading.Finish(t.Context(), sess, sess.ID, tools.ToolContext{}, decision)
	return msg.ID
}
