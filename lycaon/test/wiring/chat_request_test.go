package wiring

import (
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/api/promptadmin"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// openings gives the prompt each field of a request makes when it is the only
// one a person fills in. A nil row says why the field alone opens no chat.
func openings() map[string]*promptinput.Input {
	report := []promptattach.FramedPart{{Fence: "a,b\n1,2", Source: "report.csv"}}
	secret := []wire.MessageContentPart{{
		Content: "deploy key", Origin: wire.MessageOriginUser, Authority: wire.ContentAuthorityUser,
		TrustTier: wire.ContentTrustTierTrusted, Source: wire.ContentSourceManagedSecretSelection,
	}}
	return map[string]*promptinput.Input{
		"Text":        {TurnKind: turnkind.User, Text: "Read the report."},
		"Attachments": {TurnKind: turnkind.User, Text: "a,b\n1,2", ContentParts: promptadmin.PromptContentParts("", report, nil, nil)},
		"References":  {TurnKind: turnkind.User, Text: "a,b\n1,2", ContentParts: promptadmin.PromptContentParts("", nil, report, nil)},
		"Secrets":     {TurnKind: turnkind.User, Text: "deploy key", ContentParts: promptadmin.PromptContentParts("", nil, nil, secret)},

		"OperationID":            nil, // Names the request.
		"Mode":                   nil, // Crossed with every row above.
		"Recovery":               nil, // Repeats a prompt the chat already has.
		"RecoveryContinuationID": nil, // Goes with Recovery.
	}
}

// A finished worker starts a turn only in a chat that holds a request, so every
// way a person can open a chat has to leave one.
func TestEveryOpeningAPersonCanGiveIsARequest(t *testing.T) {
	rows := openings()
	for _, field := range reflect.VisibleFields(reflect.TypeFor[wire.PromptRequest]()) {
		in, known := rows[field.Name]
		if !known {
			t.Errorf("PromptRequest.%s has no row: can it open a chat?", field.Name)
		}
		if in == nil {
			continue
		}
		for _, mode := range wire.AllSessionModeValues() {
			t.Run(string(mode)+"/"+field.Name, func(t *testing.T) { checkOpening(t, mode, *in) })
		}
	}
	// Only a workflow that asks accepts an empty prompt, and Ask chats have none.
	t.Run("agent/empty", func(t *testing.T) {
		checkOpening(t, wire.SessionModeAgent, promptinput.Input{TurnKind: turnkind.User})
	})
}

func checkOpening(t *testing.T, mode wire.SessionMode, in promptinput.Input) {
	t.Helper()
	h := BuildForTest(t, WithRecordingLLM())
	ctx := h.OwnerCtx(t, t.Context())
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Mode: &mode}, h.ProjectDir(t, "opening"))
	testutil.FailErr(t, "create chat", err)
	mgr := h.Sessions.Manager
	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), in, in)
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
}
