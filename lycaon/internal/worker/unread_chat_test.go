package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type unreadChats struct{ err error }

func (c *unreadChats) Get(_ context.Context, id string) (*api.Session, error) {
	if c.err != nil {
		return nil, c.err
	}
	return &api.Session{ID: id, ParentSessionID: "chat", RootSessionID: "chat"}, nil
}

// A round whose chat cannot be read is neither started nor ended, and costs no
// attempt. The queue's next pass starts it once the chat is known, unless that
// chat is stopping.
func TestARoundWaitsUntilItsChatIsKnown(t *testing.T) {
	queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent")
	chats := &unreadChats{}
	id, err := queue.Enqueue(t.Context(), api.WorkerTask{
		AgentType: "implementer", Prompt: "fixture", Brief: "fixture",
		ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker", err)
	gate := lifecycle.New(chats)
	queue.SetSessionAdmission(gate.WithSessionTreeAdmission)
	executor := &countingStartExecutor{}
	poller := NewLocalWorkerPoller(queue, executor, DefaultWorkersConfig(), discardOutcomeRecorder{})
	pass := func(when string, starts int32, attempts int) {
		t.Helper()
		testutil.FailErr(t, "maintain the queue", poller.maintain(t.Context()))
		poller.claimAvailable(t.Context())
		poller.inflight.Wait()
		job, ok := queue.Get(id)
		if !ok || executor.calls.Load() != starts || job.Attempt != attempts || (job.Status == api.WorkerStatusPending) != (starts == 0) {
			t.Fatalf("%s: %d starts, job %+v", when, executor.calls.Load(), job)
		}
	}
	flight, _ := gate.Begin("chat")
	chats.err = errors.New("store unavailable")
	for range maxWorkerExecutionAttempts + 1 {
		pass("while its chat cannot be read", 0, 0)
	}
	chats.err = nil
	pass("while its chat is stopping", 0, 0)
	gate.Finish("chat", flight, nil)
	pass("once its chat is known", 1, 1)
}
