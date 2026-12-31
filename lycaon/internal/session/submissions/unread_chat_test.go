package submissions

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type unreadableChats struct {
	tree.Reader
	err error
}

func (c *unreadableChats) Get(ctx context.Context, id string) (*api.Session, error) {
	if c.err != nil {
		return nil, c.err
	}
	return c.Reader.Get(ctx, id)
}

// A prompt that waits has its chat with it, so that no failed read can end it
// or leave it waiting for another message.
func TestAWaitingPromptBeginsWithoutReadingItsChat(t *testing.T) {
	for _, restart := range []bool{false, true} {
		st := openCompletionStore(t)
		sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		var chats *unreadableChats
		start := func() *Service {
			svc := newAuthorshipService(t, st, sess.OwnerPersonID)
			chats = &unreadableChats{Reader: st.Sessions}
			svc.Gate = lifecycle.New(chats)
			svc.execute = func(ctx context.Context, _ lifecycle.Turn, id string, _ promptinput.Input, lock *promptstate.Lock) (*promptresult.Result, error) {
				defer lock.Unlock()
				_, err := svc.Gate.Capture(ctx, id)
				return &promptresult.Result{}, err
			}
			return svc
		}
		svc := start()
		row, _, err := svc.AdmitPrompt(t.Context(), sess.ID, uuid.NewString(), "work", promptinput.Input{TurnKind: turnkind.User, Text: "work"})
		testutil.FailErr(t, "admit prompt", err)
		if restart {
			svc = start()
			_, err := svc.RecoverPromptSubmissions(t.Context())
			testutil.FailErr(t, "recover prompts", err)
		}
		chats.err = errors.New("store unavailable")
		svc.Gate.Begin("another chat")
		testutil.FailErr(t, "go on with waiting prompts", svc.DrainPromptSubmissions(t.Context(), sess.ID))
		got, err := st.Submissions.GetPromptSubmission(t.Context(), row.ID)
		testutil.FailErr(t, "read receipt", err)
		if got.Status != store.PromptSubmissionComplete {
			t.Fatalf("restart %v: the waiting prompt is %s: %s", restart, got.Status, got.Error)
		}
	}
}
