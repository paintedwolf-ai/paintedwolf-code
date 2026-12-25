package wiring

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A prompt that ends its own session's workflow is carried out, not stopped by
// the stop it asked for, whichever command and workflow it is.
func TestAPromptThatEndsItsWorkflowIsCarriedOut(t *testing.T) {
	for _, start := range []string{"/options pick postgres over sqlite", "/plan split the parser"} {
		for _, exit := range []string{"/exit", "/stop"} {
			t.Run(start+" "+exit, func(t *testing.T) {
				h := BuildForTest(t, WithAutoCompleteLegs(), WithoutCoordinatorLoop())
				ctx := h.OwnerCtx(t, context.Background())
				sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, h.ProjectDir(t, "exit"))
				testutil.FailErr(t, "create session", err)
				submissions, drafts := h.Sessions.Manager.Submissions, h.Sessions.Manager.Chats.Drafts
				runs := h.Workflows.Manager.Store.Runs
				var left *api.WorkflowRun
				for _, text := range []string{start, exit} {
					if text == exit {
						left, err = runs.ActiveBySession(ctx, sess.ID)
						testutil.FailErr(t, "read the active workflow", err)
					}
					row, _, err := submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), text, promptinput.Input{TurnKind: turnkind.User, Text: text})
					testutil.FailErr(t, "admit "+text, err)
					_, err = submissions.RunPromptSubmission(ctx, row.ID)
					testutil.FailErr(t, "run "+text, err)
					if draft := drafts.Snapshot(sess.ID); len(draft.QueueItems) > 0 {
						_, err = drafts.Send(ctx, sess.ID, draft.Revision)
						testutil.FailErr(t, "send "+text+" while work runs", err)
						testutil.FailErr(t, "run "+text, submissions.DrainPromptSubmissions(ctx, sess.ID))
					}
					row, err = submissions.GetPromptSubmission(ctx, row.ID)
					testutil.FailErr(t, "read the receipt", err)
					if row.Status != store.PromptSubmissionComplete {
						t.Fatalf("%s ended %s, want complete", text, row.Status)
					}
				}
				run, err := runs.Get(ctx, left.ID)
				testutil.FailErr(t, "read the workflow", err)
				if run.Status != api.WorkflowRunStatusCanceled {
					t.Fatalf("workflow %s is %s, want canceled", run.WorkflowID, run.Status)
				}
			})
		}
	}
}

// What is linked behind such a command is not part of it: it stays the next
// request, neither carried out with the command nor stopped by it.
func TestAPromptLinkedBehindAnExitIsTheNextRequest(t *testing.T) {
	h := BuildForTest(t, WithAutoCompleteLegs(), WithoutCoordinatorLoop())
	ctx := h.OwnerCtx(t, context.Background())
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, h.ProjectDir(t, "exit"))
	testutil.FailErr(t, "create session", err)
	submissions, drafts := h.Sessions.Manager.Submissions, h.Sessions.Manager.Chats.Drafts
	admit := func(text string) *store.PromptSubmission {
		row, _, err := submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), text, promptinput.Input{TurnKind: turnkind.User, Text: text})
		testutil.FailErr(t, "admit "+text, err)
		return row
	}
	_, err = submissions.RunPromptSubmission(ctx, admit("/plan split the parser").ID)
	testutil.FailErr(t, "start the workflow", err)
	var ids []string
	for _, text := range []string{"/exit", "Now split the tests."} {
		row := admit(text)
		testutil.FailErr(t, "place the draft", submissions.RouteDraft(ctx, row, text))
		ids = append(ids, row.ID)
	}
	_, err = drafts.Link(ctx, sess.ID, drafts.Snapshot(sess.ID).Revision, ids)
	testutil.FailErr(t, "link the drafts", err)
	_, err = submissions.DrainNext(ctx, sess.ID)
	testutil.FailErr(t, "run the head", err)

	exit, err := submissions.GetPromptSubmission(ctx, ids[0])
	testutil.FailErr(t, "read the command's receipt", err)
	next, err := submissions.GetPromptSubmission(ctx, ids[1])
	testutil.FailErr(t, "read the next receipt", err)
	if exit.Status != store.PromptSubmissionComplete || next.Status == store.PromptSubmissionCanceled || next.Status == store.PromptSubmissionInterrupted {
		t.Errorf("the command ended %s and the prompt behind it is %s", exit.Status, next.Status)
	}
	if drafts.Snapshot(sess.ID).Hold {
		t.Error("the prompt behind the command waits for the person")
	}
}
