package transcript

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type recordingFeedback struct {
	calls int
	last  string
}

func (f *recordingFeedback) TryResolveUserFeedback(_ context.Context, _, _, _, message string) error {
	f.calls++
	f.last = message
	return nil
}

type nopWorkflowTranscript struct{}

func (nopWorkflowTranscript) StampMessages(context.Context, string, []api.Message) error {
	return nil
}

type getMessageHookStore struct {
	Transcript
	getMessage func(ctx context.Context, sessionID, messageID string) (api.Message, error)
}

func (s *getMessageHookStore) GetMessage(ctx context.Context, sessionID, messageID string) (api.Message, error) {
	if s.getMessage != nil {
		return s.getMessage(ctx, sessionID, messageID)
	}
	return s.Transcript.GetMessage(ctx, sessionID, messageID)
}

func TestAppendContinuationDuplicateReloadFailure(t *testing.T) {
	t.Run("failed GetMessage returns error and sends no feedback", func(t *testing.T) {
		ctx := t.Context()
		repos := storetest.New(t, testdbseed.DefaultProjectID)
		sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)

		readErr := errors.New("sqlite busy reading duplicate row")
		hooked := &getMessageHookStore{
			Transcript: repos.Transcript,
			getMessage: func(context.Context, string, string) (api.Message, error) {
				return api.Message{}, readErr
			},
		}
		fb := &recordingFeedback{}
		svc := New(repos.Sessions, hooked, repos.Turns, repos.People, nil)
		svc.SetWorkflow(&WorkflowDomains{Feedback: fb, Transcript: nopWorkflowTranscript{}})

		owner, err := repos.People.HostOwner(ctx)
		testutil.FailErr(t, "host owner", err)
		first := promptinput.Input{Text: "stored original", SubmissionID: "dup-msg-1", AuthorPersonID: owner.ID}
		if _, err := svc.AppendContinuation(ctx, sess.ID, first, nil); err != nil {
			t.Fatalf("initial AppendContinuation failed: %v", err)
		}
		if fb.calls != 1 {
			t.Fatalf("initial feedback calls = %d want 1", fb.calls)
		}

		retry := promptinput.Input{Text: "unstored retry copy", SubmissionID: "dup-msg-1", AuthorPersonID: owner.ID}
		got, err := svc.AppendContinuation(ctx, sess.ID, retry, nil)
		if !errors.Is(err, readErr) {
			t.Fatalf("duplicate reload failure err = %v want %v (got msg=%+v)", err, readErr, got)
		}
		if got.ID != "" {
			t.Fatalf("expected zero message on reload failure, got %+v", got)
		}
		if fb.calls != 1 {
			t.Fatalf("feedback calls after failed duplicate reload = %d want 1 (no feedback sent)", fb.calls)
		}
	})

	t.Run("empty stored row on duplicate returns error and sends no feedback", func(t *testing.T) {
		ctx := t.Context()
		repos := storetest.New(t, testdbseed.DefaultProjectID)
		sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)

		hooked := &getMessageHookStore{
			Transcript: repos.Transcript,
			getMessage: func(context.Context, string, string) (api.Message, error) {
				return api.Message{}, nil
			},
		}
		fb := &recordingFeedback{}
		svc := New(repos.Sessions, hooked, repos.Turns, repos.People, nil)
		svc.SetWorkflow(&WorkflowDomains{Feedback: fb, Transcript: nopWorkflowTranscript{}})

		owner, err := repos.People.HostOwner(ctx)
		testutil.FailErr(t, "host owner", err)
		first := promptinput.Input{Text: "stored original", SubmissionID: "dup-msg-2", AuthorPersonID: owner.ID}
		if _, err := svc.AppendContinuation(ctx, sess.ID, first, nil); err != nil {
			t.Fatalf("initial AppendContinuation failed: %v", err)
		}

		retry := promptinput.Input{Text: "unstored retry copy", SubmissionID: "dup-msg-2", AuthorPersonID: owner.ID}
		got, err := svc.AppendContinuation(ctx, sess.ID, retry, nil)
		if err == nil {
			t.Fatalf("expected error when duplicate reload returns empty message, got msg=%+v", got)
		}
		if fb.calls != 1 {
			t.Fatalf("feedback calls after empty duplicate reload = %d want 1", fb.calls)
		}
	})

	t.Run("successful duplicate reload returns stored message", func(t *testing.T) {
		ctx := t.Context()
		repos := storetest.New(t, testdbseed.DefaultProjectID)
		sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)

		fb := &recordingFeedback{}
		svc := New(repos.Sessions, repos.Transcript, repos.Turns, repos.People, nil)
		svc.SetWorkflow(&WorkflowDomains{Feedback: fb, Transcript: nopWorkflowTranscript{}})

		owner, err := repos.People.HostOwner(ctx)
		testutil.FailErr(t, "host owner", err)
		first := promptinput.Input{Text: "stored original", SubmissionID: "dup-msg-3", AuthorPersonID: owner.ID}
		stored, err := svc.AppendContinuation(ctx, sess.ID, first, nil)
		testutil.FailErr(t, "initial AppendContinuation", err)

		retry := promptinput.Input{Text: "different retry text", SubmissionID: "dup-msg-3", AuthorPersonID: owner.ID}
		got, err := svc.AppendContinuation(ctx, sess.ID, retry, nil)
		testutil.FailErr(t, "duplicate AppendContinuation", err)
		if got.ID != stored.ID || got.Content != "stored original" {
			t.Fatalf("duplicate returned %+v want stored original %s", got, stored.ID)
		}
		if fb.calls != 2 || fb.last != "stored original" {
			t.Fatalf("feedback calls=%d last=%q want 2 / stored original", fb.calls, fb.last)
		}
	})
}
