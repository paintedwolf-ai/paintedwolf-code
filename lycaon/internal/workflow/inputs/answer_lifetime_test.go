//go:build integration

package inputs_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// An answer waits for the model for exactly as long as the chat holds the
// question and no message with the answer, on the host that received it and on
// the next one.
func TestAnswerLastsAsLongAsItsQuestion(t *testing.T) {
	const call = "call_lifetime"
	for _, delivered := range []bool{true, false} {
		for _, removed := range []bool{true, false} {
			for state := range 4 {
				restarted, askedAgain := state&1 != 0, state&2 != 0
				t.Run(fmt.Sprintf("delivered=%t/question removed=%t/restarted=%t/asked again=%t", delivered, removed, restarted, askedAgain), func(t *testing.T) {
					fx := setupAskUserIntegration(t)
					run, err := fx.wfMgr.Starts.StartHuman(fx.ctx, fx.sess.ID, wire.StartWorkflowRunRequest{
						WorkflowID: "ask-user-int", WorkflowVersion: "1.0.0",
					})
					testutil.FailErr(t, "StartHuman", err)
					waiting := func() []wire.Message {
						t.Helper()
						answers, err := fx.wfMgr.Asks.UndeliveredAnswers(fx.ctx, fx.sess.ID)
						testutil.FailErr(t, "read waiting answers", err)
						return answers
					}
					if len(waiting()) != 0 {
						t.Fatal("an answer waits before a question was asked")
					}
					phaseID := openChoiceAsk(t, fx, fx.ctx, call)
					testutil.FailErr(t, "add message", fx.repositories.Transcript.AppendMessages(fx.ctx, fx.sess.ID, wire.Message{
						ID: "later", Role: wire.MessageRoleUser, Content: "later",
					}))
					_, err = fx.wfMgr.Feedback.ResolveUserDecision(fx.ctx, fx.sess.ID, run.ID, phaseID, []string{"Log triage"}, "")
					testutil.FailErr(t, "ResolveUserDecision", err)
					if delivered {
						testutil.FailErr(t, "record answer", fx.repositories.Transcript.AppendMessages(fx.ctx, fx.sess.ID, waiting()...))
						if len(waiting()) != 0 {
							t.Fatal("the answer waits although the chat holds it")
						}
					}
					if askedAgain {
						openChoiceAsk(t, fx, fx.ctx, "call_again")
					}
					anchor := "later"
					if removed {
						anchor = "msg-" + call
					}
					storetest.Rewind(t, fx.repositories.Rewind, fx.sess.ID, anchor)
					if restarted {
						fx.wfMgr.Asks.ForgetSession(fx.sess.ID)
					}
					if got := len(waiting()); (got == 0) != removed || got > 1 {
						t.Fatalf("waiting answers = %d", got)
					}
				})
			}
		}
	}
}

// The same holds for a question that the workflow asks, whose card stands for
// it in the chat. A phase that asks again gets every answer to the model.
func TestWorkflowAnswerLastsAsLongAsItsCard(t *testing.T) {
	for _, delivered := range []bool{true, false} {
		for _, removed := range []bool{true, false} {
			for state := range 4 {
				restarted, askedAgain := state&1 != 0, state&2 != 0
				t.Run(fmt.Sprintf("delivered=%t/card removed=%t/restarted=%t/asked again=%t", delivered, removed, restarted, askedAgain), func(t *testing.T) {
					fx := setupAskUserIntegration(t)
					question := &workflowdef.UserFeedbackPrompt{Prompt: "Which ring?", ResponseType: wire.FeedbackResponseSingleChoice, Options: []string{"copper", "silver"}}
					manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
						ID: "asks", Version: "1.0.0",
						PhaseDefs: []workflowdef.PhaseDef{{
							ID: "ask", CompleteWhen: "user_decision:ask,silver", Next: "done",
							OnEnter: workflowdef.PhaseOnEnter{RequestUserFeedback: question},
						}, {ID: "done"}},
					})
					fx.wfMgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"asks@1.0.0": manifest})
					run, err := fx.wfMgr.Starts.StartHuman(fx.ctx, fx.sess.ID, wire.StartWorkflowRunRequest{WorkflowID: "asks", WorkflowVersion: "1.0.0"})
					testutil.FailErr(t, "StartHuman", err)
					testutil.FailErr(t, "add message", fx.repositories.Transcript.AppendMessages(fx.ctx, fx.sess.ID, wire.Message{
						ID: "later", Role: wire.MessageRoleUser, Content: "later",
					}))
					waiting := func() []wire.Message {
						t.Helper()
						answers, err := fx.wfMgr.Asks.UndeliveredAnswers(fx.ctx, fx.sess.ID)
						testutil.FailErr(t, "read waiting answers", err)
						return answers
					}
					answer := func() {
						t.Helper()
						_, err := fx.wfMgr.Feedback.ResolveUserDecision(fx.ctx, fx.sess.ID, run.ID, "ask", []string{"copper"}, "")
						testutil.FailErr(t, "ResolveUserDecision", err)
					}
					if len(waiting()) != 0 {
						t.Fatal("an answer waits before the question was answered")
					}
					answer()
					want := 1
					if delivered {
						testutil.FailErr(t, "record answer", fx.repositories.Transcript.AppendMessages(fx.ctx, fx.sess.ID, waiting()...))
						if len(waiting()) != 0 {
							t.Fatal("the answer waits although the chat holds it")
						}
					}
					if askedAgain {
						_, err = fx.wfMgr.Feedback.Vars.Stamp(fx.ctx, run.ID, func(_ context.Context, _ *wire.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
							return runstate.SetDecisionPending(runstate.CloneAskVars(vars), "ask", question.Prompt, question.Options), true, nil
						})
						testutil.FailErr(t, "ask again", err)
						answer()
						want++
					}
					anchor := "later"
					if removed {
						msgs, err := fx.repositories.Transcript.GetMessages(fx.ctx, fx.sess.ID)
						testutil.FailErr(t, "read messages", err)
						var cardID string
						for _, msg := range msgs {
							if msg.WorkflowFeedback != nil && msg.WorkflowRunID == run.ID && msg.WorkflowFeedback.PhaseID == "ask" {
								cardID = msg.ID
								break
							}
						}
						if cardID == "" {
							t.Fatal("question card missing from transcript")
						}
						anchor, want = cardID, 0
					}
					storetest.Rewind(t, fx.repositories.Rewind, fx.sess.ID, anchor)
					if restarted {
						fx.wfMgr.Asks.ForgetSession(fx.sess.ID)
					}
					if got := len(waiting()); got != want {
						t.Fatalf("waiting answers = %d, want %d", got, want)
					}
				})
			}
		}
	}
}
