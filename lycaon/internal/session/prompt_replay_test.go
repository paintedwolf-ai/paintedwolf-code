package session

import (
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// After a restart each prompt is a draft or was already asked, never both: a
// change made to a draft always counts, and what was asked is asked once, as sent.
func TestARecoveredPromptIsEitherADraftOrAlreadyAsked(t *testing.T) {
	texts := []string{"Read main.go.", "Then go.mod.", "Then the tests."}
	type crash struct {
		// linked prompts opened the interrupted turn, sent ones followed inside
		// it, and the rest were still drafts.
		linked, sent int
		// stored reports whether the opening message was written.
		stored bool
	}
	var crashes []crash
	for linked := range len(texts) + 1 {
		for sent := range len(texts) - linked + 1 {
			crashes = append(crashes, crash{linked, sent, true})
		}
		if linked > 0 {
			crashes = append(crashes, crash{linked, 0, false})
		}
	}
	for _, crash := range crashes {
		t.Run(fmt.Sprintf("%+v", crash), func(t *testing.T) {
			ctx := t.Context()
			before, repos := newTestManager(t)
			sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			dir := t.TempDir()
			testdbseed.BindSessionWorkspace(t, repos.DB(), sess.ID, dir)
			ids := make([]string, len(texts))
			inputs := make([]promptinput.Input, len(texts))
			for i, text := range texts {
				in := promptinput.Input{TurnKind: turnkind.User, Text: text}
				row, _, err := before.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), text, in)
				testutil.FailErr(t, "admit the prompt", err)
				in.SubmissionID = row.ID
				ids[i], inputs[i] = row.ID, in
			}
			asked := crash.linked + crash.sent
			var want []string
			if crash.linked > 0 {
				_, _, err = repos.Submissions.ClaimPromptSubmissions(ctx, ids[:crash.linked])
				testutil.FailErr(t, "claim the opening prompts", err)
				opening := promptinput.Coalesce(inputs[:crash.linked])
				_, err = before.Runner.Turns.Begin(ctx, sess, opening)
				testutil.FailErr(t, "begin the turn", err)
				if crash.stored {
					_, err = before.Runner.Instructions.Apply(ctx, sess.ID, opening)
					testutil.FailErr(t, "store the opening message", err)
				}
				want = append(want, opening.Text)
			}
			for _, in := range inputs[crash.linked:asked] {
				in.Continuation = true
				_, err = before.Runner.Instructions.Apply(ctx, sess.ID, in)
				testutil.FailErr(t, "store a prompt sent into the turn", err)
				want = append(want, in.Text)
			}
			_, err = repos.Turns.RecoverTurns(ctx)
			testutil.FailErr(t, "recover the turn", err)

			after := newTestManagerWithStore(t, repos)
			workers := &queueRoundWorkerQueue{jobs: []api.WorkerTask{{
				ID: "job", ParentSessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID,
				WorkspacePath: dir, Status: api.WorkerStatusRunning,
			}}}
			after.SetWorkerQueue(workers, nil)
			recovered, err := after.Submissions.RecoverPromptSubmissions(ctx)
			testutil.FailErr(t, "recover the prompts", err)
			if !slices.Equal(recovered, ids) {
				t.Fatalf("recovered %v, want %v", recovered, ids)
			}
			testutil.FailErr(t, "drain while a worker runs", after.Submissions.DrainPromptSubmissions(ctx, sess.ID))

			draft := after.Chats.Drafts.Snapshot(sess.ID)
			var drafts []string
			for _, item := range draft.QueueItems {
				drafts = append(drafts, item.ID)
				changed := "Changed: " + item.Text
				want = append(want, changed)
				draft, err = after.Chats.Drafts.UpdateText(ctx, sess.ID, draft.Revision, item.ID, changed)
				testutil.FailErr(t, "change the draft", err)
			}
			if !slices.Equal(drafts, ids[asked:]) {
				t.Errorf("drafts = %v, want the prompts not asked yet %v", drafts, ids[asked:])
			}

			workers.jobs = nil
			testutil.FailErr(t, "drain after the worker", after.Submissions.DrainPromptSubmissions(ctx, sess.ID))
			messages, err := repos.Transcript.GetMessages(ctx, sess.ID)
			testutil.FailErr(t, "read the messages", err)
			var got []string
			for _, message := range messages {
				if api.IsUserInstructionMessage(message) {
					got = append(got, message.Content)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("prompts asked = %q, want %q", got, want)
			}
			for i, id := range ids {
				row, err := repos.Submissions.GetPromptSubmission(ctx, id)
				testutil.FailErr(t, "read the receipt", err)
				if row.Status != store.PromptSubmissionComplete {
					t.Errorf("prompt %d ended %s: %s", i, row.Status, row.Error)
				}
			}
		})
	}
}
