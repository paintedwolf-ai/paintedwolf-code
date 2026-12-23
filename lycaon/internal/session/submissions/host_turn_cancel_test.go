package submissions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAdmittedHostTurnCancelsBehindTheStopPromptLock(t *testing.T) {
	st := openCompletionStore(t)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	svc := newAuthorshipService(t, st, "")
	stopLock := svc.promptLocks.Acquire(sess.ID)
	stopLock.Lock()
	t.Cleanup(stopLock.Unlock)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	admitted := make(chan struct{})
	finished := make(chan error, 1)
	id := uuid.NewString()
	go func() {
		_, err := svc.HostTurnWithAdmission(ctx, sess.ID, store.PromptSubmissionOriginLoopWake,
			promptinput.Input{TurnKind: turnkind.HostSignal, SubmissionID: id, Text: "resume worker wait",
				HostSignal: &promptinput.HostSignal{Kind: api.MessageKindHostLoopWake, ID: "loop_wake"}}, &store.SubmissionAdmission{AfterCommit: func() error {
				close(admitted)
				return nil
			}})
		finished <- err
	}()
	select {
	case <-admitted:
	case <-time.After(5 * time.Second):
		t.Fatal("host turn was never admitted")
	}
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled host turn returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled host turn is still waiting for the held stop lock")
	}
	row, err := st.Submissions.GetPromptSubmission(t.Context(), id)
	testutil.FailErr(t, "read canceled host receipt", err)
	if row.Status != store.PromptSubmissionInterrupted {
		t.Fatalf("canceled host receipt status = %q, want interrupted", row.Status)
	}
}
