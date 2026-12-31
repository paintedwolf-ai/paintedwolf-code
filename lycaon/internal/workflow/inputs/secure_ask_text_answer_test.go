package inputs_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowinputs "github.com/lycaon/lycaon/internal/workflow/inputs"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSecureAskOrdinaryAnswer(t *testing.T) {
	const answer = "Please create a new disposable password."
	for _, path := range []string{"replay", "reload", "cancel"} {
		t.Run(path, func(t *testing.T) {
			mgr, store, _, _ := testManagerWithRegistry(t)
			mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"ask-user-host@1.0.0": askUserTestManifest()})
			ctx := workflowCaller(t, store)
			run, err := startRun(ctx, mgr, "sess-1", "ask-user-host", "1.0.0")
			testutil.FailErr(t, "start run", err)
			request := workflowinputs.UserInputRequest{
				Prompt: "Enter the password", ResponseType: api.FeedbackResponseSecret, ToolCallID: "password-question",
				Secret: &workflowdef.SecretInputSpec{Name: "Account password", Purpose: "Sign in", Scope: "chat"},
			}
			handle, err := mgr.Asks.RequestUserInput(ctx, run.SessionID, request)
			testutil.FailErr(t, "open secure question", err)
			mgr.Asks.SetSecretCapture(func(context.Context, workflowinputs.SecretCaptureRequest) (workflowinputs.SecretCaptureResult, error) {
				t.Fatal("ordinary answer entered protected capture")
				return workflowinputs.SecretCaptureResult{}, nil
			})
			if path == "cancel" {
				_, err = mgr.Controls.Cancel(ctx, run.ID, "question withdrawn")
				testutil.FailErr(t, "cancel pending run", err)
				_, err = mgr.Feedback.ResolveUserFeedback(ctx, run.SessionID, run.ID, handle.PhaseID, answer)
				if !errors.Is(err, runstate.ErrFeedbackNotPending) {
					t.Fatalf("late feedback error = %v", err)
				}
				return
			}
			// Reload also repairs a question whose announcement never reached the transcript.
			if path == "replay" {
				mgr.Asks.AnnouncePendingAsk(ctx, run.SessionID)
			}
			pending, err := json.Marshal(workflowinputs.AskUserAnswerBody{Status: "pending", PhaseID: handle.PhaseID})
			testutil.FailErr(t, "encode pending result", err)
			toolRow := api.Message{ID: "ask-result", Role: api.MessageRoleTool, Content: string(pending),
				ToolResult: &api.ToolResult{Tool: "ask_user", ToolCallID: request.ToolCallID, Content: string(pending)}}
			testutil.FailErr(t, "append pending tool result", store.Transcript.AppendMessages(ctx, run.SessionID, toolRow))
			current, err := mgr.Feedback.ResolveUserFeedback(runstate.WithExpectedRevision(ctx, handle.IssuedRevision), run.SessionID, run.ID, handle.PhaseID, answer)
			testutil.FailErr(t, "answer through ordinary feedback", err)
			if path == "replay" {
				replayed, err := mgr.Asks.RequestUserInput(ctx, run.SessionID, request)
				testutil.FailErr(t, "replay original tool call", err)
				if replayed.PhaseID != handle.PhaseID || replayed.ResponseType != api.FeedbackResponseSecret || replayed.Secret == nil {
					t.Fatal("replay lost the secure question")
				}
			} else {
				ui, err := mgr.Presentation.ComputeRunUI(ctx, current)
				testutil.FailErr(t, "reload workflow presentation", err)
				if ui.PendingFeedback != nil {
					t.Fatal("answered question still pending on reload")
				}
			}
			msgs, err := store.Transcript.GetMessages(ctx, run.SessionID)
			testutil.FailErr(t, "read question and answer", err)
			assertSecureQuestionCard(t, msgs, handle.PhaseID, answer)
			body := takeAnswer(t, mgr, store, run.SessionID, request.ToolCallID)
			if body.ResponseType != "text" || body.Response != answer || body.OffMenu {
				t.Fatal("the model was not given the ordinary typed answer")
			}
		})
	}
}

func assertSecureQuestionCard(t *testing.T, msgs []api.Message, phaseID, answer string) {
	t.Helper()
	var questions int
	for _, msg := range msgs {
		if card := msg.WorkflowFeedback; card != nil && card.PhaseID == phaseID {
			questions++
			if card.ResponseType != "secret" || card.Secret == nil || card.Answer != answer {
				t.Fatal("question lost its secure specification or its ordinary answer")
			}
		}
	}
	if questions != 1 {
		t.Fatalf("question cards = %d", questions)
	}
}
