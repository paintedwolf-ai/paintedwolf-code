package session

import (
	"slices"
	"strconv"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// After a restart each prompt is a draft or a stored message, never both: a
// change made to a draft always counts, and a stored prompt runs again as sent.
func TestARecoveredPromptIsEitherADraftOrAStoredMessage(t *testing.T) {
	texts := []string{"Read main.go.", "Then go.mod.", "Then the tests."}
	for stored := range len(texts) + 1 {
		t.Run(strconv.Itoa(stored)+" stored", func(t *testing.T) {
			ctx := t.Context()
			before, repos := newTestManager(t)
			sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			dir := t.TempDir()
			testdbseed.BindSessionWorkspace(t, repos.DB(), sess.ID, dir)
			ids := make([]string, len(texts))
			for i, text := range texts {
				in := promptinput.Input{TurnKind: turnkind.User, Text: text}
				row, _, err := before.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), text, in)
				testutil.FailErr(t, "admit the prompt", err)
				ids[i] = row.ID
				if i >= stored {
					continue
				}
				_, _, err = repos.Submissions.ClaimPromptSubmission(ctx, row.ID)
				testutil.FailErr(t, "claim the prompt", err)
				in.SubmissionID, in.Continuation = row.ID, i > 0
				_, err = before.Runner.Instructions.Apply(ctx, sess.ID, in)
				testutil.FailErr(t, "store the prompt", err)
			}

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

			want := slices.Clone(texts)
			draft := after.Chats.Drafts.Snapshot(sess.ID)
			var drafts []string
			for _, item := range draft.QueueItems {
				drafts = append(drafts, item.ID)
				i := slices.Index(ids, item.ID)
				want[i] = "Changed: " + texts[i]
				draft, err = after.Chats.Drafts.UpdateText(ctx, sess.ID, draft.Revision, item.ID, want[i])
				testutil.FailErr(t, "change the draft", err)
			}
			if !slices.Equal(drafts, ids[stored:]) {
				t.Errorf("drafts = %v, want the prompts without a message %v", drafts, ids[stored:])
			}

			workers.jobs = nil
			testutil.FailErr(t, "drain after the worker", after.Submissions.DrainPromptSubmissions(ctx, sess.ID))
			messages, err := repos.Transcript.GetMessages(ctx, sess.ID)
			testutil.FailErr(t, "read the messages", err)
			var asked []string
			for _, message := range messages {
				if api.IsUserInstructionMessage(message) {
					asked = append(asked, message.Content)
				}
			}
			if !slices.Equal(asked, want) {
				t.Errorf("stored prompts = %q, want %q", asked, want)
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
