package coordgrounding

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/grounding"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/chats"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/session/turnexecution"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type failingWorkerQueue struct {
	err error
}

func (q failingWorkerQueue) ListBySession(context.Context, string, string, ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return nil, q.err
}

type failingTranscriptStore struct {
	transcript.Transcript
	err error
}

func (f failingTranscriptStore) GetMessages(context.Context, string) ([]api.Message, error) {
	return nil, f.err
}

func TestAfterPromptPropagatesQueueAndTranscriptReadErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("queue ListBySession error propagates", func(t *testing.T) {
		t.Parallel()
		sqlDB := testdbfixture.Open(t, "ambient_queue_err.db")
		testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
		repos := sessionstore.NewSQL(sqlDB)
		sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "Create", err)

		chatSvc := chats.New(repos.Sessions, nil, nil, nil, nil, chats.Lifecycle{})
		txSvc := transcript.New(repos.Sessions, repos.Transcript, repos.Turns, repos.People, nil)
		runner := turnexecution.New(repos.Sessions, repos.Turns, nil, turnexecution.Components{Transcript: txSvc})
		mgr := &session.Host{Chats: chatSvc, Runner: runner}

		queueBoom := errors.New("worker queue read failed")
		coord := NewAmbientGroundingCoordinator(failingWorkerQueue{err: queueBoom}, nil, grounding.DefaultGroundingConfig(), nil, mgr)
		err = coord.AfterPrompt(ctx, sess.ID, nil)
		if !errors.Is(err, queueBoom) {
			t.Fatalf("AfterPrompt error = %v, want %v", err, queueBoom)
		}
	})

	t.Run("transcript GetMessages error propagates", func(t *testing.T) {
		t.Parallel()
		sqlDB := testdbfixture.Open(t, "ambient_transcript_err.db")
		testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
		repos := sessionstore.NewSQL(sqlDB)
		sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "Create", err)

		transcriptBoom := errors.New("transcript read failed")
		chatSvc := chats.New(repos.Sessions, nil, nil, nil, nil, chats.Lifecycle{})
		txSvc := transcript.New(repos.Sessions, failingTranscriptStore{Transcript: repos.Transcript, err: transcriptBoom}, repos.Turns, repos.People, nil)
		runner := turnexecution.New(repos.Sessions, repos.Turns, nil, turnexecution.Components{Transcript: txSvc})
		mgr := &session.Host{Chats: chatSvc, Runner: runner}

		coord := NewAmbientGroundingCoordinator(nil, nil, grounding.DefaultGroundingConfig(), nil, mgr)
		err = coord.AfterPrompt(ctx, sess.ID, nil)
		if !errors.Is(err, transcriptBoom) {
			t.Fatalf("AfterPrompt error = %v, want %v", err, transcriptBoom)
		}
	})
}
