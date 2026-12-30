//go:build integration

package inputs_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// openChoiceAsk adds the original tool row for result projection.
func openChoiceAsk(t *testing.T, fx *askUserFixture, ctx context.Context, toolCallID string) string {
	t.Helper()
	return openAsk(t, fx, ctx, toolCallID, wire.FeedbackResponseSingleChoice, []string{"IOC reputation", "Log triage"})
}

func openAsk(t *testing.T, fx *askUserFixture, ctx context.Context, toolCallID string, form wire.FeedbackResponseType, options []string) string {
	t.Helper()
	args := map[string]any{"prompt": "Which capability first?", "response_type": string(form)}
	if form.IsChoice() {
		var offered []any
		for _, option := range options {
			offered = append(offered, option)
		}
		args["options"] = offered
	}
	out, err := fx.runAskUser(ctx, args, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: fx.sess.ID,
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

// The model reads the whole answer that the card shows, in every form a
// question can be answered in, and also after the host was started again.
func TestModelReadsTheAnswerThatTheCardShows(t *testing.T) {
	options := []string{"IOC reputation", "Log triage"}
	for form, choices := range map[wire.FeedbackResponseType][]string{
		wire.FeedbackResponseText:         nil,
		wire.FeedbackResponseSingleChoice: options[:1],
		wire.FeedbackResponseMultiChoice:  options,
	} {
		for _, comment := range []string{"", "only for this week"} {
			for _, restarted := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/comment=%t/restarted=%t", form, comment != "", restarted), func(t *testing.T) {
					fx := setupAskUserIntegration(t)
					run, err := fx.wfMgr.Starts.StartHuman(fx.ctx, fx.sess.ID, wire.StartWorkflowRunRequest{
						WorkflowID: "ask-user-int", WorkflowVersion: "1.0.0",
					})
					testutil.FailErr(t, "StartHuman", err)
					phaseID := openAsk(t, fx, fx.ctx, "call_answer", form, options)
					if form == wire.FeedbackResponseText {
						_, err = fx.wfMgr.Feedback.ResolveUserFeedback(fx.ctx, fx.sess.ID, run.ID, phaseID, "Both, "+comment)
					} else {
						_, err = fx.wfMgr.Feedback.ResolveUserDecision(fx.ctx, fx.sess.ID, run.ID, phaseID, choices, comment)
					}
					testutil.FailErr(t, "answer", err)
					if restarted {
						fx.wfMgr.Asks.ForgetSession(fx.sess.ID)
					}

					got := takeAnswer(t, fx.wfMgr, fx.repositories, fx.sess.ID, "call_answer")
					messages, err := fx.repositories.Transcript.GetMessages(fx.ctx, fx.sess.ID)
					testutil.FailErr(t, "GetMessages", err)
					cards := feedbackMessages(messages)
					if len(cards) != 1 || cards[0].WorkflowFeedback.Answer != got.Response {
						t.Fatalf("the model reads %q, the cards are %+v", got.Response, cards)
					}
					if !strings.Contains(got.Response, comment) || !slices.Equal(got.Choices, choices) {
						t.Fatalf("answer = %+v, want choices %q and comment %q", got, choices, comment)
					}
				})
			}
		}
	}
}
