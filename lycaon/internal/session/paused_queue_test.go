package session

import (
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A queue that a person paused starts nothing until the person lets it go,
// however often the app restarts in between.
func TestAPausedQueueStaysPausedAcrossRestarts(t *testing.T) {
	for waiting := 1; waiting <= 3; waiting++ {
		for _, paused := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d waiting, paused=%v", waiting, paused), func(t *testing.T) {
				ctx := t.Context()
				mgr, repos := newTestManager(t)
				sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create session", err)
				testdbseed.BindSessionWorkspace(t, repos.DB(), sess.ID, t.TempDir())
				var texts []string
				for i := range waiting {
					text := fmt.Sprintf("Prompt %d.", i+1)
					row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), text, promptinput.Input{TurnKind: turnkind.User, Text: text})
					testutil.FailErr(t, "admit the prompt", err)
					testutil.FailErr(t, "place the draft", mgr.Submissions.RouteDraft(ctx, row, text))
					texts = append(texts, text)
				}
				_, err = mgr.Chats.Drafts.SetHold(ctx, sess.ID, mgr.Chats.Drafts.Snapshot(sess.ID).Revision, paused)
				testutil.FailErr(t, "set the pause", err)

				asked := func() []string {
					messages, err := repos.Transcript.GetMessages(ctx, sess.ID)
					testutil.FailErr(t, "read the messages", err)
					var got []string
					for _, message := range messages {
						if api.IsUserInstructionMessage(message) {
							got = append(got, message.Content)
						}
					}
					return got
				}
				start := func() {
					mgr = newTestManagerWithStore(t, repos)
					_, err := mgr.Submissions.RecoverPromptSubmissions(ctx)
					testutil.FailErr(t, "recover the prompts", err)
					testutil.FailErr(t, "drain after the start", mgr.Submissions.DrainPromptSubmissions(ctx, sess.ID))
				}
				for restart := range 2 {
					start()
					if !paused {
						break
					}
					if got := asked(); len(got) != 0 {
						t.Fatalf("restart %d started the paused prompts %q", restart+1, got)
					}
					draft := mgr.Chats.Drafts.Snapshot(sess.ID)
					if !draft.Hold || len(draft.QueueItems) != waiting {
						t.Fatalf("restart %d shows the queue as %+v, want it paused with %d prompts", restart+1, draft, waiting)
					}
				}
				if paused {
					_, err = mgr.Chats.Drafts.SetHold(ctx, sess.ID, mgr.Chats.Drafts.Snapshot(sess.ID).Revision, false)
					testutil.FailErr(t, "end the pause", err)
					testutil.FailErr(t, "drain after the pause", mgr.Submissions.DrainPromptSubmissions(ctx, sess.ID))
				}
				if got := asked(); !slices.Equal(got, texts) {
					t.Fatalf("asked %q, want each waiting prompt once: %q", got, texts)
				}
			})
		}
	}
}
