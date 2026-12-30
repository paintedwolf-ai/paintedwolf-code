//go:build integration

package inputs_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// openChoiceAsk adds the original tool row for result projection.
func openChoiceAsk(t *testing.T, fx *askUserFixture, ctx context.Context, toolCallID string) string {
	t.Helper()
	out, err := fx.runAskUser(ctx, map[string]any{
		"prompt":        "Which capability first?",
		"response_type": "single_choice",
		"options":       []any{"IOC reputation", "Log triage"},
	}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: fx.sess.ID,
		Agent:      orchestration.ProfileCoordinator,
		ToolCallID: toolCallID}})
	testutil.FailErr(t, "ask_user", err)
	var body map[string]any
	testutil.FailErr(t, "unmarshal", json.Unmarshal([]byte(out), &body))
	testutil.FailErr(t, "AppendMessages", fx.repositories.Transcript.AppendMessages(ctx, fx.sess.ID, wire.Message{
		ID:      "msg-" + toolCallID,
		Role:    wire.MessageRoleTool,
		Content: out,
		ToolResult: &wire.ToolResult{
			Tool:       "ask_user",
			ToolCallID: toolCallID,
			Content:    out,
		},
	}))
	phaseID, _ := body["phase_id"].(string)
	return phaseID
}

func TestAskUserMarksOffMenuAnswers(t *testing.T) {
	t.Run("picked option is not off menu", func(t *testing.T) {
		fx := setupAskUserIntegration(t)
		ctx := context.Background()
		run, err := fx.wfMgr.Starts.StartHuman(ctx, fx.sess.ID, wire.StartWorkflowRunRequest{
			WorkflowID: "ask-user-int", WorkflowVersion: "1.0.0",
		})
		testutil.FailErr(t, "StartHuman", err)
		phaseID := openChoiceAsk(t, fx, ctx, "call_on_menu")

		_, err = fx.wfMgr.Feedback.ResolveUserDecision(fx.ctx, fx.sess.ID, run.ID, phaseID, []string{"Log triage"}, "")
		testutil.FailErr(t, "ResolveUserDecision", err)

		got := takeAnswer(t, fx.wfMgr, fx.repositories, fx.sess.ID, "call_on_menu")
		if got.OffMenu || got.Response != "Log triage" {
			t.Fatalf("answer = %+v, want the listed option", got)
		}
	})

	t.Run("answer past the options is off menu", func(t *testing.T) {
		fx := setupAskUserIntegration(t)
		ctx := context.Background()
		run, err := fx.wfMgr.Starts.StartHuman(ctx, fx.sess.ID, wire.StartWorkflowRunRequest{
			WorkflowID: "ask-user-int", WorkflowVersion: "1.0.0",
		})
		testutil.FailErr(t, "StartHuman", err)
		phaseID := openChoiceAsk(t, fx, ctx, "call_off_menu")

		_, err = fx.wfMgr.Feedback.ResolveUserDecision(fx.ctx, fx.sess.ID, run.ID, phaseID, []string{"All of the above"}, "")
		testutil.FailErr(t, "ResolveUserDecision", err)

		got := takeAnswer(t, fx.wfMgr, fx.repositories, fx.sess.ID, "call_off_menu")
		if !got.OffMenu || got.Response != "All of the above" {
			t.Fatalf("answer = %+v, want one outside the options", got)
		}
	})
}
