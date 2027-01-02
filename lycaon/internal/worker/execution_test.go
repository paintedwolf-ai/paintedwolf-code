package worker

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func testMockConfig(t *testing.T) *llm.MockConfig {
	t.Helper()
	cfg, err := llm.LoadMockConfig()
	if err != nil {
		t.Fatalf("load mock config: %v", err)
	}
	return cfg
}

func wireExecutionCloseoutPolicy(t *testing.T, manager *session.Host) {
	t.Helper()
	loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
	testutil.FailErr(t, "create closeout policy loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load closeout policy", err)
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load closeout hints", err)
	formatter := guidance.NewStaticRejectFormatter(hints)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorCoordinatorCloseoutCheck)
	manager.SetWorkflowHints(hints, nil)
	manager.SetRejectFormatter(formatter)
	manager.SetOARPipeline(pipeline, oar.NewRenderer(formatter, nil))
}

func newExecutionStack(t *testing.T) (*session.Host, *SQLQueue, *LocalWorkerExecutor, *LocalWorkerPoller) {
	t.Helper()
	queue := newTestQueue(t, DefaultWorkersConfig().Poller.MaxConcurrency, testdbseed.DefaultProjectID)
	testdbseed.InsertProjectRoot(t, queue.store.db, testdbseed.DefaultProjectID, t.TempDir())
	store := store.NewSQL(queue.store.db.(db.ReadHandle))
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(testMockConfig(t)), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.SetWorkerQueue(queue.reads, queue, queue.Branches)
	wireExecutionCloseoutPolicy(t, mgr)
	cfg := DefaultWorkersConfig()
	queue.SetWorkersConfig(cfg)
	exec := NewLocalWorkerExecutor(mgr.Workers, queue, mgr.Workspace, mgr.Submissions, mgr.Runner.Transcript, mgr.Runner.Execution, mgr.WorkerRecords, mgr.Workers.Cancellations)
	exec.SetPromptInjects(promptstest.InjectRenderer(t))
	poller := NewLocalWorkerPoller(queue, queue.reads, exec, cfg, discardOutcomeRecorder{})
	queue.SetRunningCancel(poller.Abort)
	return mgr, queue, exec, poller
}

func createParentSession(t *testing.T, queue *SQLQueue, posture api.SessionPosture) *api.Session {
	t.Helper()
	parent, err := store.NewSQL(queue.store.db.(db.ReadHandle)).Sessions.Create(t.Context(), api.CreateSessionRequest{
		ProjectID: testdbseed.DefaultProjectID, Posture: posture,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	return parent
}

func TestCancelMidRun(t *testing.T) {
	queue := newTestQueue(t, 2, testdbseed.DefaultProjectID, "parent")
	exec := newBlockExecutor()
	cfg := DefaultWorkersConfig()
	poller := NewLocalWorkerPoller(queue, queue.reads, exec, cfg, discardOutcomeRecorder{})
	queue.SetRunningCancel(poller.Abort)
	ctx := context.Background()

	id, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		Prompt:          "fixture",
		Brief:           "fixture",
		AgentType:       "implementer",
		ParentSessionID: "parent",
		ProjectID:       testdbseed.DefaultProjectID,
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "queue.EnqueueWithProjectID failed", err)
	poller.claimAvailable(ctx)

	select {
	case <-exec.started:
	case <-t.Context().Done():
		t.Fatal("execute did not start")
	}

	if err := queue.Cancel(ctx, id, nil); err != nil {
		testutil.FailErr(t, "queue.Cancel failed", err)
	}
	poller.inflight.Wait()

	got, ok := queue.reads.Get(id)
	if !ok {
		t.Fatal("task missing")
	}
	if got.Status != api.WorkerStatusCanceled {
		t.Fatalf("status = %q", got.Status)
	}
}

// blockExecutor works until it is canceled, or until hold closes when it ignores cancellation.
type blockExecutor struct {
	hold          chan struct{}
	started       chan struct{}
	finished      chan struct{}
	ignoresCancel bool
}

func newBlockExecutor() *blockExecutor {
	return &blockExecutor{
		hold:     make(chan struct{}),
		started:  make(chan struct{}),
		finished: make(chan struct{}),
	}
}

func (b *blockExecutor) Execute(ctx context.Context, task api.WorkerTask, run WorkerRunContext) (api.WorkerResult, error) {
	defer close(b.finished)
	close(b.started)
	canceled := ctx.Done()
	if b.ignoresCancel {
		canceled = nil
	}
	select {
	case <-b.hold:
		return api.WorkerResult{}, context.Canceled
	case <-canceled:
		return api.WorkerResult{}, ctx.Err()
	}
}

func TestConcurrencyCapEnforced(t *testing.T) {
	cfg := DefaultWorkersConfig()
	cfg.Poller.MaxConcurrency = 2
	queue := newTestQueue(t, cfg.Poller.MaxConcurrency, testdbseed.DefaultProjectID, "s")
	queue.SetWorkersConfig(cfg)

	var running int32
	exec := &countingExecutor{running: &running}
	poller := NewLocalWorkerPoller(queue, queue.reads, exec, cfg, discardOutcomeRecorder{})

	ctx := context.Background()
	for i := 0; i < 4; i++ {
		_, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
			Prompt:          "fixture",
			Brief:           "fixture",
			AgentType:       "implementer",
			ParentSessionID: "s",
			ProjectID:       testdbseed.DefaultProjectID,
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "queue.EnqueueWithProjectID failed", err)
	}

	pollCtx, stopPolling := context.WithCancel(ctx)
	polled := make(chan struct{})
	go func() { poller.Run(pollCtx); close(polled) }()
	t.Cleanup(func() { stopPolling(); <-polled })

	testutil.WaitFor(t, "two tasks run at once", func() bool {
		return atomic.LoadInt32(&running) >= 2
	})

	if n := atomic.LoadInt32(&running); n > 2 {
		t.Fatalf("running = %d, want <= 2", n)
	}
}

type countingExecutor struct {
	running *int32
}

func (c *countingExecutor) Execute(ctx context.Context, task api.WorkerTask, run WorkerRunContext) (api.WorkerResult, error) {
	atomic.AddInt32(c.running, 1)
	defer atomic.AddInt32(c.running, -1)
	<-ctx.Done()
	return api.WorkerResult{}, ctx.Err()
}

func TestParentMessageCapAfterWorkers(t *testing.T) {
	mgr, queue, _, poller := newExecutionStack(t)
	poller.Outcomes = NewOutcomeDelivery(queue, queue.reads, &SessionOutcomeBridge{Results: mgr.Workers.Results})
	ctx := context.Background()
	dir := t.TempDir()

	parent := createParentSession(t, queue, api.SessionPostureOrchestrate)
	pollCtx, stopPolling := context.WithCancel(t.Context())
	polled := make(chan struct{})
	go func() {
		defer close(polled)
		_ = poller.Run(pollCtx)
	}()
	t.Cleanup(func() {
		stopPolling()
		<-polled
	})

	for i := 0; i < 5; i++ {
		_, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{AgentType: "implementer",
			ParentSessionID: parent.ID,
			ProjectID:       testdbseed.DefaultProjectID,
			WorkspacePath:   dir,
			Prompt:          "work",
			Brief:           "fixture",
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "queue.EnqueueWithProjectID failed", err)
	}

	testutil.WaitFor(t, "five tasks complete", func() bool {
		failed, err := queue.reads.List(ctx, testdbseed.DefaultProjectID, api.WorkerStatusFailed)
		testutil.FailErr(t, "list failed workers", err)
		if len(failed) != 0 {
			t.Fatalf("worker failed: %s", failed[0].Error)
		}
		tasks, err := queue.reads.List(ctx, testdbseed.DefaultProjectID, api.WorkerStatusComplete)
		testutil.FailErr(t, "list completed workers", err)
		return len(tasks) >= 5
	})

	var msgs []api.Message
	delivered := 0
	testutil.WaitFor(t, "five worker deliveries reach parent transcript", func() bool {
		var readErr error
		msgs, readErr = mgr.Runner.Transcript.GetMessages(ctx, parent.ID)
		testutil.FailErr(t, "mgr.GetMessages failed", readErr)
		delivered = 0
		for _, m := range msgs {
			if m.WorkerSummary == nil {
				continue
			}
			if m.Role != api.MessageRoleUser || m.Origin != api.MessageOriginHost || !strings.Contains(m.WorkerSummary.Envelope, "<task ") {
				t.Fatalf("worker delivery = %+v, want a host message with its completion envelope", m)
			}
			delivered++
		}
		return delivered >= 5
	})
	if delivered != 5 {
		t.Fatalf("worker deliveries = %d, want 5", delivered)
	}
	if len(msgs) > 20 {
		t.Fatalf("parent messages = %d, want <= 20", len(msgs))
	}
}

func TestLocalWorkerPollerRunWaitsForInflightOnCancel(t *testing.T) {
	queue := newTestQueue(t, 2, testdbseed.DefaultProjectID, "parent")
	block := newBlockExecutor()
	block.ignoresCancel = true
	cfg := DefaultWorkersConfig()
	poller := NewLocalWorkerPoller(queue, queue.reads, block, cfg, discardOutcomeRecorder{})
	queue.SetRunningCancel(poller.Abort)

	ctx := context.Background()
	_, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{AgentType: "implementer",
		Prompt:          "fixture",
		Brief:           "fixture",
		ParentSessionID: "parent",
		ProjectID:       testdbseed.DefaultProjectID,
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "queue.EnqueueWithProjectID failed", err)

	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = poller.Run(runCtx)
	}()

	poller.claimAvailable(runCtx)

	testutil.AwaitClosed(t, "execute started", block.started)

	cancel()
	select {
	case <-runDone:
		t.Fatal("Run returned before inflight executor settled")
	case <-time.After(50 * time.Millisecond):
	}
	close(block.hold)
	testutil.AwaitClosed(t, "inflight executor finished", block.finished)
	testutil.AwaitClosed(t, "Run returned after inflight executor settled", runDone)
}

func (*blockExecutor) AbortWorkerRuntime(context.Context, api.WorkerTask) error { return nil }

func (*countingExecutor) AbortWorkerRuntime(context.Context, api.WorkerTask) error { return nil }
