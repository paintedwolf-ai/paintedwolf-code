package workflows

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// A prompt that ends its own session's workflow is carried out, not stopped by
// the stop it asked for, whichever command and workflow it is.
func TestAPromptThatEndsItsWorkflowIsCarriedOut(t *testing.T) {
	for _, start := range []string{"/options pick postgres over sqlite", "/plan split the parser"} {
		for _, exit := range []string{"/exit", "/stop"} {
			t.Run(start+" "+exit, func(t *testing.T) {
				h := wiring.BuildForTest(t, wiring.WithAutoCompleteLegs(), wiring.WithoutCoordinatorLoop())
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

// What the person sent behind such a command is not part of it: it is the next
// request, whatever it carries and however it was sent.
func TestAPromptBehindAnExitIsTheNextRequest(t *testing.T) {
	const next = "Now split the tests."
	carries := map[string]func(*testing.T, *wiring.Harness, string, *promptinput.Input){
		"text": func(*testing.T, *wiring.Harness, string, *promptinput.Input) {},
		"a file": func(_ *testing.T, _ *wiring.Harness, _ string, in *promptinput.Input) {
			in.ContentParts = []api.MessageContentPart{{
				Content: next, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted,
			}, {
				Content: "attached", Origin: api.MessageOriginAttachment, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted,
			}}
		},
		"a place": func(t *testing.T, h *wiring.Harness, session string, in *promptinput.Input) {
			sess, err := h.Store.Sessions.Get(t.Context(), session)
			testutil.FailErr(t, "read the session", err)
			target := api.NavigationTarget{ProjectID: sess.ProjectID, Path: "main.go", EntryKind: api.NavigationEntryKindFile}
			testutil.FailErr(t, "read the workspace root", h.DB.QueryRowContext(t.Context(),
				`SELECT workspace_root_id FROM sessions WHERE id = ?`, session).Scan(&target.RootID))
			in.SourceContext = &api.SourceContext{Locations: []api.NavigationTarget{target}}
		},
	}
	for _, exit := range []string{"/exit", "/stop"} {
		for name, carry := range carries {
			for _, sent := range []string{"behind it", "linked to it", "while it is sent"} {
				if sent == "linked to it" && name != "text" {
					continue
				}
				t.Run(exit+" "+name+" "+sent, func(t *testing.T) {
					h := wiring.BuildForTest(t, wiring.WithAutoCompleteLegs(), wiring.WithoutCoordinatorLoop())
					ctx := h.OwnerCtx(t, context.Background())
					sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, h.ProjectDir(t, "exit"))
					testutil.FailErr(t, "create session", err)
					submissions, drafts := h.Sessions.Manager.Submissions, h.Sessions.Manager.Chats.Drafts
					admit := func(text string, carry func(*testing.T, *wiring.Harness, string, *promptinput.Input)) *store.PromptSubmission {
						in := promptinput.Input{TurnKind: turnkind.User, Text: text}
						carry(t, h, sess.ID, &in)
						row, _, err := submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), text, in)
						testutil.FailErr(t, "admit "+text, err)
						if in.RidesQueue() {
							testutil.FailErr(t, "place the draft", submissions.RouteDraft(ctx, row, text))
						}
						return row
					}
					_, err = submissions.RunPromptSubmission(ctx, admit("/plan split the parser", carries["text"]).ID)
					testutil.FailErr(t, "start the workflow", err)
					ids := []string{admit(exit, carries["text"]).ID, admit(next, carry).ID}
					switch sent {
					case "linked to it":
						_, err = drafts.Link(ctx, sess.ID, drafts.Snapshot(sess.ID).Revision, ids)
						testutil.FailErr(t, "link the drafts", err)
					case "while it is sent":
						_, err = drafts.Send(ctx, sess.ID, drafts.Snapshot(sess.ID).Revision)
						testutil.FailErr(t, "send the command", err)
					}
					testutil.FailErr(t, "run the prompts", submissions.DrainPromptSubmissions(ctx, sess.ID))

					for _, id := range ids {
						row, err := submissions.GetPromptSubmission(ctx, id)
						testutil.FailErr(t, "read the receipt", err)
						if row.Status != store.PromptSubmissionComplete {
							t.Errorf("a prompt ended %s, want it carried out: %s", row.Status, row.InputJSON)
						}
					}
					if draft := drafts.Snapshot(sess.ID); draft.Hold || draft.Sending || len(draft.QueueItems) > 0 {
						t.Errorf("the draft is %+v, want it empty and free", draft)
					}

					msgs, err := h.Store.Transcript.GetMessages(ctx, sess.ID)
					testutil.FailErr(t, "read stored transcript", err)
					var userMsgs []api.Message
					for _, msg := range msgs {
						if msg.Role == api.MessageRoleUser && msg.Kind == "" {
							userMsgs = append(userMsgs, msg)
						}
					}
					if len(userMsgs) != 3 || userMsgs[0].Content != "/plan split the parser" || userMsgs[1].Content != exit || userMsgs[2].Content != next {
						t.Fatalf("stored user requests = %+v, want [/plan split the parser, %s, %s]", userMsgs, exit, next)
					}
					// The next request opens the chat's ambient workflow.
					exited := userMsgs[1].WorkflowRunID
					if exited == "" || userMsgs[0].WorkflowRunID != exited || userMsgs[2].WorkflowRunID == exited {
						t.Errorf("requests ran in workflows %q, %q and %q, want the first two in one and the next request outside it", userMsgs[0].WorkflowRunID, exited, userMsgs[2].WorkflowRunID)
					}
					switch name {
					case "a file":
						parts := userMsgs[2].ContentParts
						if len(parts) != 2 || parts[0].Content != next || parts[0].Origin != api.MessageOriginUser || parts[1].Content != "attached" || parts[1].Origin != api.MessageOriginAttachment {
							t.Errorf("next request content parts = %+v, want [%q (user), %q (attachment)]", parts, next, "attached")
						}
					case "a place":
						sc := userMsgs[2].SourceContext
						if sc == nil || len(sc.Locations) != 1 || sc.Locations[0].ProjectID != sess.ProjectID || sc.Locations[0].RootID == "" || sc.Locations[0].Path != "main.go" || sc.Locations[0].EntryKind != api.NavigationEntryKindFile {
							t.Errorf("next request source context = %+v, want main.go in project %s", sc, sess.ProjectID)
						}
					}
				})
			}
		}
	}
}
