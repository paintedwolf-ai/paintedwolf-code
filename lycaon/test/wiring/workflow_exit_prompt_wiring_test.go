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
				submissions := h.Sessions.Manager.Submissions
				for _, text := range []string{start, exit} {
					row, _, err := submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), text, promptinput.Input{TurnKind: turnkind.User, Text: text})
					testutil.FailErr(t, "admit "+text, err)
					_, err = submissions.RunPromptSubmission(ctx, row.ID)
					testutil.FailErr(t, "run "+text, err)
					row, err = submissions.GetPromptSubmission(ctx, row.ID)
					testutil.FailErr(t, "read the receipt", err)
					if row.Status != store.PromptSubmissionComplete {
						t.Fatalf("%s ended %s, want complete", text, row.Status)
					}
				}
				run, err := h.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sess.ID)
				testutil.FailErr(t, "read the active workflow", err)
				if run != nil {
					t.Fatalf("workflow %s still runs", run.WorkflowID)
				}
			})
		}
	}
}
