package worker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/pkg/api"
)

// recordingHub captures worker SSE publish calls for terminal-event assertions.
type recordingHub struct {
	mu     sync.Mutex
	events []api.WorkerEvent
}

func (h *recordingHub) Publish(_ context.Context, topic api.EventTopic, _ events.PublishKey, data any) error {
	if topic != api.EventTopicWorker {
		return nil
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	var we api.WorkerEvent
	if err := json.Unmarshal(raw, &we); err != nil {
		return err
	}
	{
		h.mu.Lock()
		h.events = append(h.events, we)
		h.mu.Unlock()
	}
	return nil
}

func (h *recordingHub) Subscribe(context.Context, events.Subscription) (<-chan api.EventEnvelope, func(), error) {
	return nil, func() {}, nil
}

func (h *recordingHub) SubscriberCount() int { return 0 }

func (h *recordingHub) terminalCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, e := range h.events {
		if e.Status == api.WorkerStatusCanceled {
			n++
		}
	}
	return n
}

type discardedCancellations struct{}

func (discardedCancellations) Append(context.Context, string, workeroutcomes.CancellationInput) error {
	return nil
}

func (discardedCancellations) Terminal(context.Context, string, string) {}

// setupRunningWorker creates a running task with a child session.
func setupRunningWorker(t *testing.T, queue *SQLQueue, childSessionID string) string {
	t.Helper()
	ctx := context.Background()
	testdbseed.InsertSession(t, queue.store.db, "parent-1", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, queue.store.db, childSessionID, testdbseed.DefaultProjectID)
	jobID, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent-1",
		ProjectID:       testdbseed.DefaultProjectID,
		AgentType:       "implementer",
		Prompt:          "edit readme",
		Brief:           "fixture",
		WorkspacePath:   t.TempDir(),
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "Enqueue", err)
	claimed, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "ClaimNext", err)
	if claimed.Status != api.WorkerStatusRunning {
		t.Fatalf("claimed status = %q want running", claimed.Status)
	}
	testutil.FailErr(t, "SetChildSessionID", queue.SetChildSessionID(ctx, jobID, childSessionID))
	return jobID
}

func TestCancelRunningGracefulOutlivesRequest(t *testing.T) {
	queue := newTestQueue(t, 2, testdbseed.DefaultProjectID)
	hub := recordWorkerEvents(t, queue)
	svc := &CancelService{Queue: queue, Tasks: queue.reads, Events: discardedCancellations{}, Cancellations: discardedCancellations{}}

	const child = "child-outlives"
	jobID := setupRunningWorker(t, queue, child)

	reqCtx, reqCancel := context.WithCancel(context.Background())
	out, err := svc.CancelForSession(reqCtx, "parent-1", jobID, "coordinator stop")
	testutil.FailErr(t, "CancelForSession", err)
	if out.Status != api.WorkerStatusRunning {
		t.Fatalf("interim status = %q want running", out.Status)
	}
	// The worker closes out itself; the request does not wait for it.
	if task, ok := queue.reads.Get(jobID); !ok || task.Status != api.WorkerStatusRunning {
		t.Fatalf("handler finalized the task; want still running, got %v", task)
	}
	if n := hub.terminalCount(); n != 0 {
		t.Fatalf("terminal SSE = %d before poller finalize; handler must not finalize", n)
	}

	reqCancel()
	// Simulate poller finalization.
	result := api.WorkerResult{Status: "canceled", Response: "canceled", Summary: "canceled"}
	testutil.FailErr(t, "FinishCanceled (poller)", queue.FinishCanceled(context.Background(), jobID, &result))
	waitWorkerEvents(t, queue)
	if task, ok := queue.reads.Get(jobID); !ok || task.Status != api.WorkerStatusCanceled {
		t.Fatalf("task status = %v want canceled", task)
	}
	if n := hub.terminalCount(); n != 1 {
		t.Fatalf("terminal SSE = %d; want exactly one (poller sole finalize)", n)
	}
	// Repeated finalization is inert.
	testutil.FailErr(t, "FinishCanceled (repeat)", queue.FinishCanceled(context.Background(), jobID, &result))
	waitWorkerEvents(t, queue)
	if n := hub.terminalCount(); n != 1 {
		t.Fatalf("terminal SSE = %d after repeat finalize; idempotency guard must prevent double SSE", n)
	}
}

// Pending and held cancellations finalize synchronously with one terminal event.
func TestCancelPendingAndHeldWorkersFinalizeSynchronously(t *testing.T) {
	ctx := context.Background()
	mgr, queue, _, _ := newExecutionStack(t)
	dir := t.TempDir()
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "README.md"), []byte("base\n"), 0o644))
	gittest.InitCommit(t, dir, "init")
	hub := recordWorkerEvents(t, queue)

	parent, err := mgr.Chats.CreateForProject(ctx, testdbseed.DefaultProjectID, api.SessionPostureBuild)
	testutil.FailErr(t, "Create parent", err)

	svc := &CancelService{
		Queue:  queue,
		Tasks:  queue.reads,
		Events: mgr.Coordinator.Workers,
		Reports: ChangeReportDeps{
			Messages: func(context.Context, string) ([]api.Message, error) { return nil, nil },
		},
	}

	for _, status := range []api.WorkerStatus{api.WorkerStatusPending, api.WorkerStatusHeld} {
		jobID, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
			ParentSessionID: parent.ID,
			ProjectID:       testdbseed.DefaultProjectID,
			WorkspacePath:   dir,
			AgentType:       "implementer",
			Prompt:          "work",
			Brief:           "fixture",
			Status:          status,
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "Enqueue", err)

		before := hub.terminalCount()
		out, err := svc.CancelJob(ctx, jobID, "test")
		testutil.FailErr(t, "CancelJob", err)
		if out.Status != api.WorkerStatusCanceled {
			t.Fatalf("status=%s: cancel status %q want canceled", status, out.Status)
		}
		if task, ok := queue.reads.Get(jobID); !ok || task.Status != api.WorkerStatusCanceled {
			t.Fatalf("status=%s: task not canceled", status)
		}
		waitWorkerEvents(t, queue)
		if got := hub.terminalCount() - before; got != 1 {
			t.Fatalf("status=%s: terminal SSE = %d want 1", status, got)
		}
	}
}

func recordWorkerEvents(t *testing.T, queue *SQLQueue) *recordingHub {
	t.Helper()
	hub := &recordingHub{}
	outbox := eventoutbox.New(queue.store.db, hub)
	queue.SetEventOutbox(outbox)
	outbox.Start(t.Context())
	t.Cleanup(func() { testutil.FailErr(t, "close worker event delivery", outbox.Close()) })
	return hub
}

func waitWorkerEvents(t *testing.T, queue *SQLQueue) {
	t.Helper()
	testutil.WaitFor(t, "committed worker events reach the hub", func() bool {
		var pending int
		testutil.FailErr(t, "count queued events", queue.store.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM event_outbox").Scan(&pending))
		return pending == 0
	})
}
