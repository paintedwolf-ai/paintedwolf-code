package session

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// unreadableHold fails every read of a stored hold while broken is set.
type unreadableHold struct {
	store.SubmissionRepository
	broken bool
}

func (u *unreadableHold) QueueHeld(ctx context.Context, sessionID string) (bool, error) {
	if u.broken {
		return false, errors.New("the hold cannot be read")
	}
	return u.SubmissionRepository.QueueHeld(ctx, sessionID)
}

// A queue whose hold cannot be read waits and says so; once it can be read, it
// goes on as it was left.
func TestAQueueWithAnUnreadableHoldWaits(t *testing.T) {
	for _, paused := range []bool{true, false} {
		t.Run(fmt.Sprintf("paused=%v", paused), func(t *testing.T) {
			ctx := t.Context()
			repos := storetest.New(t, testdbseed.DefaultProjectID)
			holds := &unreadableHold{SubmissionRepository: repos.Submissions}
			repos.Submissions = holds
			mgr := newTestManagerWithStore(t, repos)
			sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			testdbseed.BindSessionWorkspace(t, repos.DB(), sess.ID, t.TempDir())
			row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "prompt", promptinput.Input{TurnKind: turnkind.User, Text: "Read main.go."})
			testutil.FailErr(t, "admit the prompt", err)
			testutil.FailErr(t, "place the draft", mgr.Submissions.RouteDraft(ctx, row, "Read main.go."))
			_, err = mgr.Chats.Drafts.SetHold(ctx, sess.ID, mgr.Chats.Drafts.Snapshot(sess.ID).Revision, paused)
			testutil.FailErr(t, "set the pause", err)

			after := newTestManagerWithStore(t, repos)
			for _, broken := range []bool{true, false} {
				holds.broken = broken
				testutil.FailErr(t, "drain", after.Submissions.DrainPromptSubmissions(ctx, sess.ID))
				waits := broken || paused
				draft := after.Chats.Drafts.Snapshot(sess.ID)
				if draft.Hold != waits || (len(draft.QueueItems) == 1) != waits {
					t.Errorf("unreadable=%v: queue = %+v, want it to wait: %v", broken, draft, waits)
				}
				if asked := userTexts(t, repos, sess.ID); (len(asked) == 0) != waits {
					t.Errorf("unreadable=%v: asked %q", broken, asked)
				}
			}
		})
	}
}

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

				asked := func() []string { return userTexts(t, repos, sess.ID) }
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
