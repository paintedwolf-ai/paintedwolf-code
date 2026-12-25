package wiring

import (
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A finished worker starts a turn only in a chat that holds a request, so every
// way a person can open a chat has to leave one.
func TestEveryOpeningAPersonCanGiveIsARequest(t *testing.T) {
	words := promptinput.Input{TurnKind: turnkind.User, Text: "Read the report."}
	file := promptinput.Input{TurnKind: turnkind.User, Text: "report.csv", ContentParts: []wire.MessageContentPart{{
		Content: "report.csv", Origin: wire.MessageOriginAttachment, TrustTier: wire.ContentTrustTierUntrusted,
	}}}
	for _, tc := range []struct {
		name string
		mode wire.SessionMode
		in   promptinput.Input
	}{
		{"agent, words", wire.SessionModeAgent, words},
		{"agent, only a file", wire.SessionModeAgent, file},
		{"agent, nothing", wire.SessionModeAgent, promptinput.Input{TurnKind: turnkind.User}},
		{"ask, words", wire.SessionModeAsk, words},
		{"ask, only a file", wire.SessionModeAsk, file},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := BuildForTest(t, WithRecordingLLM())
			ctx := h.OwnerCtx(t, t.Context())
			sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Mode: &tc.mode}, h.ProjectDir(t, "opening"))
			testutil.FailErr(t, "create chat", err)
			mgr := h.Sessions.Manager
			row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), tc.in, tc.in)
			testutil.FailErr(t, "admit prompt", err)
			_, err = mgr.Submissions.RunPromptSubmission(ctx, row.ID)
			testutil.FailErr(t, "run prompt", err)

			run, err := h.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sess.ID)
			testutil.FailErr(t, "read workflow", err)
			if run != nil {
				vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, run.ID)
				testutil.FailErr(t, "read workflow request", err)
				if runstate.FeedbackPending(vars, runstate.WorkflowRequestFeedbackID) {
					_, err = h.Workflows.Manager.Feedback.ResolveUserFeedback(ctx, sess.ID, run.ID, runstate.WorkflowRequestFeedbackID, "Summarize it.")
					testutil.FailErr(t, "answer the question", err)
				}
			}
			history, err := h.Store.Transcript.GetMessages(ctx, sess.ID)
			testutil.FailErr(t, "read chat", err)
			if !mgr.Coordinator.Loading.HasRequest(ctx, sess, history) {
				t.Fatal("a result owed to this chat would wait for the person to write again")
			}
		})
	}
}
