package contract

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// terminalExecutor ends each job the way its prompt names.
type terminalExecutor struct{}

func (terminalExecutor) Execute(_ context.Context, task api.WorkerTask, _ worker.WorkerRunContext) (api.WorkerResult, error) {
	switch task.Prompt {
	case "fail":
		return api.WorkerResult{}, &worker.PermanentExecutionError{Err: errors.New("fixture failure")}
	case "cancel":
		return api.WorkerResult{Status: "canceled"}, nil
	default:
		return api.WorkerResult{Status: "complete"}, nil
	}
}

func (terminalExecutor) AbortWorkerRuntime(context.Context, api.WorkerTask) error { return nil }

type outcomeEvent struct{ jobID, kind, status string }

// outcomeLog reports each delivered outcome on a channel.
type outcomeLog struct{ events chan outcomeEvent }

func (l outcomeLog) OnWorkerComplete(_ context.Context, jobID string, r api.WorkerResult) error {
	l.events <- outcomeEvent{jobID, "complete", r.Status}
	return nil
}
func (l outcomeLog) OnWorkerFailed(_ context.Context, jobID string, _ error) error {
	l.events <- outcomeEvent{jobID, "failed", ""}
	return nil
}
func (outcomeLog) OnOutcomeDelivered(context.Context, api.WorkerTask) {}

// Every terminal queue transition the poller commits publishes its outcome:
// completion, permanent failure and cancellation each reach the recorder once.
func TestWorkerPollerTerminalQueueOpsNotifyOutcomes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sqlDB := testdbfixture.Open(t, "poller-outcomes.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	parent, err := store.NewSQL(sqlDB).Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	services := worker.NewSQLServices(sqlDB, 3)
	queue := services.Queue
	log := outcomeLog{events: make(chan outcomeEvent, 16)}
	cfg := worker.DefaultWorkersConfig()
	poller := worker.NewLocalWorkerPoller(queue, services.Tasks, terminalExecutor{}, cfg, log)

	want := map[string]outcomeEvent{}
	for _, tc := range []outcomeEvent{{kind: "complete", status: "complete"}, {kind: "failed"}, {kind: "complete", status: "canceled"}} {
		prompt := map[string]string{"": "fail", "complete": "complete", "canceled": "cancel"}[tc.status]
		id, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
			AgentType: "implementer", Prompt: prompt, Brief: prompt, ParentSessionID: parent.ID, ProjectID: testdbseed.DefaultProjectID,
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "enqueue "+prompt, err)
		tc.jobID = id
		want[id] = tc
	}

	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- poller.Run(runCtx) }()

	got := map[string]outcomeEvent{}
	var runErr error
	stoppedEarly := false
	for len(got) < len(want) {
		select {
		case ev := <-log.events:
			if _, dup := got[ev.jobID]; dup {
				stop()
				<-done
				t.Fatalf("outcome for %s published twice", ev.jobID)
			}
			got[ev.jobID] = ev
		case runErr = <-done:
			stoppedEarly = true
		}
		if stoppedEarly {
			break
		}
	}
	stop()
	if !stoppedEarly {
		runErr = <-done
	}
	// Drain any remaining events published before Run exited so duplicate
	// deliveries of the final outcome are never missed.
	for {
		select {
		case ev := <-log.events:
			if _, dup := got[ev.jobID]; dup {
				t.Fatalf("outcome for %s published twice", ev.jobID)
			}
			got[ev.jobID] = ev
		default:
			goto drained
		}
	}
drained:
	if stoppedEarly {
		t.Fatalf("poller exited early with %v after %d/%d outcomes", runErr, len(got), len(want))
	}
	if !errors.Is(runErr, context.Canceled) {
		t.Fatalf("poller stopped with %v", runErr)
	}
	if len(got) != len(want) {
		t.Fatalf("observed %d outcomes, want %d (%+v)", len(got), len(want), got)
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("job %s outcome = %+v, want %+v", id, got[id], w)
		}
	}
}
