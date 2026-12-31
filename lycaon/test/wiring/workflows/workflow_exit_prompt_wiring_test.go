package workflows

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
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
	carries := exitNextCarries(next)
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
					admit := func(text string, carry func(*testing.T, *wiring.Harness, string, *promptinput.Input)) (*store.PromptSubmission, promptinput.Input) {
						in := promptinput.Input{TurnKind: turnkind.User, Text: text}
						carry(t, h, sess.ID, &in)
						row, _, err := submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), text, in)
						testutil.FailErr(t, "admit "+text, err)
						if in.RidesQueue() {
							testutil.FailErr(t, "place the draft", submissions.RouteDraft(ctx, row, text))
						}
						return row, in
					}
					planRow, _ := admit("/plan split the parser", carries["text"])
					_, err = submissions.RunPromptSubmission(ctx, planRow.ID)
					testutil.FailErr(t, "start the workflow", err)
					exitRow, _ := admit(exit, carries["text"])
					nextRow, wantNext := admit(next, carry)
					ids := []string{exitRow.ID, nextRow.ID}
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
					assertStoredNextRequest(t, h, ctx, sess.ID, nextRow.ID, wantNext)
				})
			}
		}
	}
}

func assertStoredNextRequest(t *testing.T, h *wiring.Harness, ctx context.Context, sessionID, submissionID string, want promptinput.Input) {
	t.Helper()
	msgs, err := h.Store.Transcript.GetMessages(ctx, sessionID)
	testutil.FailErr(t, "read stored messages", err)
	idx := slices.IndexFunc(msgs, func(m api.Message) bool { return m.ID == submissionID })
	if idx < 0 {
		t.Fatalf("no stored message for prompt %s in %d messages", submissionID, len(msgs))
	}
	got := msgs[idx]
	if got.Content != want.Text {
		t.Errorf("stored message content = %q, want %q", got.Content, want.Text)
	}
	if got.Kind != "" {
		t.Errorf("stored message kind = %q, want normal user message", got.Kind)
	}
	if len(want.ContentParts) > 0 {
		if len(got.ContentParts) != len(want.ContentParts) {
			t.Fatalf("stored content parts = %+v, want %+v", got.ContentParts, want.ContentParts)
		}
		for i, wantPart := range want.ContentParts {
			gotPart := got.ContentParts[i]
			if gotPart.Content != wantPart.Content || gotPart.Origin != wantPart.Origin ||
				gotPart.Authority != wantPart.Authority || gotPart.TrustTier != wantPart.TrustTier {
				t.Errorf("content part %d = %+v, want %+v", i, gotPart, wantPart)
			}
		}
	}
	if want.SourceContext != nil {
		if got.SourceContext == nil || !slices.Equal(got.SourceContext.Locations, want.SourceContext.Locations) {
			t.Errorf("stored source context = %+v, want %+v", got.SourceContext, want.SourceContext)
		}
	}
}

func exitNextCarries(next string) map[string]func(*testing.T, *wiring.Harness, string, *promptinput.Input) {
	return map[string]func(*testing.T, *wiring.Harness, string, *promptinput.Input){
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
}

// A restart between /exit completing and the queued prompt behind it running
// preserves the prompt's text, file, and place as the next request.
func TestRestartBetweenExitAndNextPrompt(t *testing.T) {
	const next = "Now split the tests."
	for name, carry := range exitNextCarries(next) {
		t.Run(name, func(t *testing.T) {
			storeDir := t.TempDir()
			var (
				watchMu     sync.Mutex
				watchExit   bool
				cancelDrain context.CancelFunc
			)
			h := wiring.BuildForTestAt(t, storeDir, wiring.WithAutoCompleteLegs(), wiring.WithoutCoordinatorLoop(), wiring.WithStoreCommitObserver(func(writes []db.TableWrite) {
				watchMu.Lock()
				active, cancel := watchExit, cancelDrain
				watchMu.Unlock()
				if !active || cancel == nil {
					return
				}
				for _, w := range writes {
					if w.Table == "workflow_runs" && w.Op == "update" {
						cancel()
						return
					}
				}
			}))
			ctx := h.OwnerCtx(t, context.Background())
			sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, h.ProjectDir(t, "exit-restart"))
			testutil.FailErr(t, "create session", err)
			submissions := h.Sessions.Manager.Submissions
			admit := func(text string, c func(*testing.T, *wiring.Harness, string, *promptinput.Input)) (*store.PromptSubmission, promptinput.Input) {
				in := promptinput.Input{TurnKind: turnkind.User, Text: text}
				c(t, h, sess.ID, &in)
				row, _, err := submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), text, in)
				testutil.FailErr(t, "admit "+text, err)
				if in.RidesQueue() {
					testutil.FailErr(t, "place draft", submissions.RouteDraft(ctx, row, text))
				}
				return row, in
			}
			planRow, _ := admit("/plan split the parser", func(*testing.T, *wiring.Harness, string, *promptinput.Input) {})
			_, err = submissions.RunPromptSubmission(ctx, planRow.ID)
			testutil.FailErr(t, "start workflow", err)
			left, err := h.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sess.ID)
			testutil.FailErr(t, "read active workflow", err)

			exitRow, _ := admit("/exit", func(*testing.T, *wiring.Harness, string, *promptinput.Input) {})
			nextRow, wantNext := admit(next, carry)

			drainCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			watchMu.Lock()
			watchExit, cancelDrain = true, cancel
			watchMu.Unlock()
			_ = submissions.DrainPromptSubmissions(drainCtx, sess.ID)
			watchMu.Lock()
			watchExit = false
			watchMu.Unlock()

			gotExit, err := submissions.GetPromptSubmission(ctx, exitRow.ID)
			testutil.FailErr(t, "read exit receipt before restart", err)
			if gotExit.Status != store.PromptSubmissionComplete {
				t.Fatalf("exit receipt before restart = %s, want complete", gotExit.Status)
			}
			gotNext, err := submissions.GetPromptSubmission(ctx, nextRow.ID)
			testutil.FailErr(t, "read next receipt before restart", err)
			if gotNext.Status != store.PromptSubmissionQueued {
				t.Fatalf("next receipt before restart = %s, want queued", gotNext.Status)
			}
			testutil.FailErr(t, "close before restart", h.Close())

			after := wiring.BuildForTestAt(t, storeDir, wiring.WithAutoCompleteLegs(), wiring.WithoutCoordinatorLoop())
			afterCtx := after.OwnerCtx(t, context.Background())
			_, err = after.Sessions.Manager.Submissions.RecoverPromptSubmissions(afterCtx)
			testutil.FailErr(t, "recover after restart", err)
			testutil.FailErr(t, "drain after restart", after.Sessions.Manager.Submissions.DrainPromptSubmissions(afterCtx, sess.ID))

			for _, id := range []string{exitRow.ID, nextRow.ID} {
				row, err := after.Sessions.Manager.Submissions.GetPromptSubmission(afterCtx, id)
				testutil.FailErr(t, "read receipt after restart", err)
				if row.Status != store.PromptSubmissionComplete {
					t.Errorf("receipt %s after restart = %s, want complete", id, row.Status)
				}
			}
			run, err := after.Workflows.Manager.Store.Runs.Get(afterCtx, left.ID)
			testutil.FailErr(t, "read workflow after restart", err)
			if run.Status != api.WorkflowRunStatusCanceled {
				t.Errorf("workflow after restart = %s, want canceled", run.Status)
			}
			if draft := after.Sessions.Manager.Chats.Drafts.Snapshot(sess.ID); draft.Hold || draft.Sending || len(draft.QueueItems) > 0 {
				t.Errorf("draft after restart = %+v, want empty and free", draft)
			}
			assertStoredNextRequest(t, after, afterCtx, sess.ID, nextRow.ID, wantNext)
		})
	}
}

// A prompt sent concurrently while /exit is actively stopping the workflow
// survives and runs as the next request with its text, file, and place intact.
func TestPromptSentWhileExitRuns(t *testing.T) {
	const next = "Now split the tests."
	for name, carry := range exitNextCarries(next) {
		t.Run(name, func(t *testing.T) {
			var (
				watchMu       sync.Mutex
				watchExit     bool
				exitOnce      sync.Once
				exitCommitted = make(chan struct{})
			)
			h := wiring.BuildForTest(t, wiring.WithAutoCompleteLegs(), wiring.WithoutCoordinatorLoop(), wiring.WithStoreCommitObserver(func(writes []db.TableWrite) {
				watchMu.Lock()
				active := watchExit
				watchMu.Unlock()
				if !active {
					return
				}
				for _, w := range writes {
					if w.Table == "workflow_runs" && w.Op == "update" {
						exitOnce.Do(func() { close(exitCommitted) })
						return
					}
				}
			}))
			ctx := h.OwnerCtx(t, context.Background())
			sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, h.ProjectDir(t, "exit-concurrent"))
			testutil.FailErr(t, "create session", err)
			submissions, drafts := h.Sessions.Manager.Submissions, h.Sessions.Manager.Chats.Drafts

			planRow, _, err := submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "/plan split the parser", promptinput.Input{TurnKind: turnkind.User, Text: "/plan split the parser"})
			testutil.FailErr(t, "admit plan", err)
			_, err = submissions.RunPromptSubmission(ctx, planRow.ID)
			testutil.FailErr(t, "start workflow", err)
			left, err := h.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sess.ID)
			testutil.FailErr(t, "read active workflow", err)

			exitRow, _, err := submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "/exit", promptinput.Input{TurnKind: turnkind.User, Text: "/exit"})
			testutil.FailErr(t, "admit exit", err)

			wantNext := promptinput.Input{TurnKind: turnkind.User, Text: next}
			carry(t, h, sess.ID, &wantNext)

			var (
				nextRow           *store.PromptSubmission
				sendErr           error
				stoppedDuringExit bool
				wg                sync.WaitGroup
			)
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-exitCommitted
				row, _, err := submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), next, wantNext)
				if errors.Is(err, lifecycle.ErrStopping) {
					stoppedDuringExit = true
					return
				}
				if err != nil {
					sendErr = err
					return
				}
				nextRow = row
				if wantNext.RidesQueue() {
					if err := submissions.RouteDraft(ctx, row, next); err != nil {
						sendErr = err
						return
					}
				}
				_, sendErr = submissions.RunPromptSubmission(ctx, row.ID)
			}()

			watchMu.Lock()
			watchExit = true
			watchMu.Unlock()
			_, exitErr := submissions.RunPromptSubmission(ctx, exitRow.ID)
			wg.Wait()
			testutil.FailErr(t, "run exit", exitErr)
			testutil.FailErr(t, "send prompt while exit ran", sendErr)
			if stoppedDuringExit {
				// Admission refused cleanly with ErrStopping while /exit held the
				// stopping gate; retrying immediately after /exit must run cleanly.
				row, _, err := submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), next, wantNext)
				testutil.FailErr(t, "retry prompt after exit", err)
				nextRow = row
				_, err = submissions.RunPromptSubmission(ctx, row.ID)
				testutil.FailErr(t, "run retried prompt after exit", err)
			}
			testutil.FailErr(t, "drain remaining prompts", submissions.DrainPromptSubmissions(ctx, sess.ID))

			for _, id := range []string{exitRow.ID, nextRow.ID} {
				row, err := submissions.GetPromptSubmission(ctx, id)
				testutil.FailErr(t, "read receipt", err)
				if row.Status != store.PromptSubmissionComplete {
					t.Errorf("receipt %s = %s, want complete", id, row.Status)
				}
			}
			run, err := h.Workflows.Manager.Store.Runs.Get(ctx, left.ID)
			testutil.FailErr(t, "read workflow", err)
			if run.Status != api.WorkflowRunStatusCanceled {
				t.Errorf("workflow = %s, want canceled", run.Status)
			}
			if draft := drafts.Snapshot(sess.ID); draft.Hold || draft.Sending || len(draft.QueueItems) > 0 {
				t.Errorf("draft = %+v, want empty and free", draft)
			}
			assertStoredNextRequest(t, h, ctx, sess.ID, nextRow.ID, wantNext)
		})
	}
}
