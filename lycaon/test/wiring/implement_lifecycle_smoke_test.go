package wiring

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type implementLifecycleState struct {
	workerTaskFinishedCount atomic.Int32
	legFinishedCount        atomic.Int32
	stage                   atomic.Int32
	consumedWorkerJobs      sync.Map
}

func newImplementLifecycleMock(state *implementLifecycleState) *llmtest.KickDrivenMock {
	coordinator := func(_ context.Context, snap llmtest.Snapshot) modelcall.Completion {
		if state.stage.CompareAndSwap(0, 1) {
			return modelcall.Completion{ToolCalls: []wire.ToolCall{{
				ID: "t1", Name: "task",
				Args: TaskToolArgs("implementer", "Build a stub main.go with a TODO marker."),
			}}}
		}
		// An explicit wait can resume with a tool result instead of a rendered
		// kick. Consume the durable worker outcome once regardless of wake type.
		if snap.LastWorkerJobID != "" {
			if _, consumed := state.consumedWorkerJobs.LoadOrStore(snap.LastWorkerJobID, true); !consumed {
				state.workerTaskFinishedCount.Add(1)
				if state.stage.CompareAndSwap(1, 2) {
					return modelcall.Completion{ToolCalls: []wire.ToolCall{
						{ID: "p1", Name: "update_progress", Args: map[string]any{
							"replace": []any{
								map[string]any{"label": "build stub", "state": "done"},
								map[string]any{"label": "resolve TODO", "state": "pending"},
							},
						}},
						{ID: "t2", Name: "task", Args: TaskToolArgs("implementer", "Resolve the TODO marker.")},
					}}
				}
				if state.stage.CompareAndSwap(2, 3) {
					return modelcall.Completion{ToolCalls: []wire.ToolCall{{
						ID: "p2", Name: "update_progress", Args: map[string]any{
							"update": []any{map[string]any{"id": "p3", "state": "done"}},
						},
					}}}
				}
			}
		}
		return state.awaitWorker()
	}
	return llmtest.NewKickDrivenMock(llmtest.KickDrivenConfig{
		Fallback: func(ctx context.Context, snap llmtest.Snapshot) modelcall.Completion {
			if snap.KickID == "" && state.stage.Load() >= 1 {
				switch {
				case strings.Contains(snap.LastUserMessage, "Resolve the TODO marker."):
					return modelcall.Completion{Content: MockWorkerCompletionJSON(
						"complete", "Resolved TODO in main.go.", []string{"TODO marker removed"},
					)}
				case strings.Contains(snap.LastUserMessage, "Build a stub main.go with a TODO marker."):
					return modelcall.Completion{Content: MockWorkerCompletionJSON(
						"partial", "Built main.go with TODO marker.", []string{"stub main.go with TODO marker"},
					)}
				}
			}
			return coordinator(ctx, snap)
		},
		OnPhaseAdvanced:      coordinator,
		OnWorkerTaskFinished: coordinator,
		OnLegFinished: func(ctx context.Context, snap llmtest.Snapshot) modelcall.Completion {
			state.legFinishedCount.Add(1)
			return coordinator(ctx, snap)
		},
	})
}

func (state *implementLifecycleState) awaitWorker() modelcall.Completion {
	if state.stage.Load() < 3 {
		return modelcall.Completion{ToolCalls: []wire.ToolCall{{
			ID: "wait-worker", Name: "wait",
			Args: map[string]any{"conditions": []any{map[string]any{"kind": "all_workers_idle"}}},
		}}}
	}
	return modelcall.Completion{Content: MockCoordinatorCloseoutMarkdown("Repair complete.", "main.go")}
}

// implementLifecycleRun is a build session driven by the lifecycle mock, with
// the coordinator loop enabled once its workflow reaches the work phase.
type implementLifecycleRun struct {
	h         *Harness
	sess      *wire.Session
	dir       string
	state     *implementLifecycleState
	recording *llmtest.RecordingClient
}

func startImplementLifecycle(t *testing.T) *implementLifecycleRun {
	t.Helper()
	state := &implementLifecycleState{}
	// Manual draining keeps worker claims deterministic.
	recording := llmtest.NewRecordingClient(newImplementLifecycleMock(state))
	h := BuildForTest(t, WithLLMClient(recording))
	limits := &implementLifecycleLimits{}
	h.Sessions.Manager.Limits.SetProvider(limits)

	ctx := context.Background()
	dir := t.TempDir()
	WriteTestProjectApprovalsAllowWrite(t, dir)
	_ = WriteImplementFixture(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "TODO.txt"), []byte("TODO: resolve later\n"), 0o600); err != nil {
		testutil.FailErr(t, "seed TODO marker", err)
	}

	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "Create session", err)
	AttachDefaultAmbient(t, h, ctx, sess.ID)
	run, err := h.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sess.ID)
	testutil.FailErr(t, "GetActive after ambient attach", err)
	if run.CurrentPhase != "boot" {
		t.Fatalf("initial phase = %q want boot", run.CurrentPhase)
	}
	h.SeedProgress(t, ctx, sess.ID)
	testutil.FailErr(t, "RecordBoardOrientReady", h.Workflows.Manager.Fanout.RecordBoardOrientReady(ctx, sess.ID, "smoke-board"))
	run, err = h.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sess.ID)
	testutil.FailErr(t, "GetActive after orient", err)
	if run.CurrentPhase != "work" {
		t.Fatalf("phase after board orient = %q want work", run.CurrentPhase)
	}

	// Fixture phase preparation must not dispatch work ahead of the human ask.
	if len(recording.AllRequests()) != 0 {
		t.Fatal("model ran during fixture preparation")
	}
	limits.enabled.Store(true)
	return &implementLifecycleRun{h: h, sess: sess, dir: dir, state: state, recording: recording}
}

// awaitPendingWorker waits for exactly one pending worker that is not a
// previously completed job.
func (r *implementLifecycleRun) awaitPendingWorker(t *testing.T, done ...string) wire.WorkerTask {
	t.Helper()
	var pending []wire.WorkerTask
	testutil.WaitFor(t, "one new worker task is pending", func() bool {
		var err error
		pending, err = r.h.Workers.Tasks.ListBySession(context.Background(), r.sess.ProjectID, r.sess.ID, wire.WorkerStatusPending)
		return err == nil && len(pending) == 1 && !slices.Contains(done, pending[0].ID)
	})
	return pending[0]
}

func (r *implementLifecycleRun) awaitIdle(t *testing.T) {
	t.Helper()
	testutil.WaitFor(t, "the session is idle", func() bool {
		got, err := r.h.Store.Sessions.Get(context.Background(), r.sess.ID)
		return err == nil && got != nil && got.Status == wire.SessionStatusIdle
	})
}

// Before any worker finishes, the coordinator waits with the worker in flight
// and queues nothing further.
func TestImplementLifecycleWaitsForWorkerNotifications(t *testing.T) {
	r := startImplementLifecycle(t)
	ctx := context.Background()
	if _, err := r.h.Sessions.Manager.Submissions.Prompt(ctx, r.sess.ID, "Build the stub and resolve any TODOs."); err != nil {
		testutil.FailErr(t, "user Prompt", err)
	}
	job := r.awaitPendingWorker(t)
	// The coordinator parks on its worker by calling wait; the turn stays open.
	testutil.WaitFor(t, "the coordinator waits on its worker", func() bool {
		for _, msg := range mustMessages(t, r.h, ctx, r.sess.ID) {
			for _, call := range msg.ToolCalls {
				if call.Name == "wait" {
					return true
				}
			}
		}
		return false
	})

	all, err := r.h.Workers.Tasks.ListBySession(ctx, r.sess.ProjectID, r.sess.ID)
	testutil.FailErr(t, "list session workers", err)
	if len(all) != 1 || all[0].ID != job.ID || all[0].Status != wire.WorkerStatusPending {
		t.Fatalf("session workers = %+v, want only the pending %s", all, job.ID)
	}
	if state := implementState(t, r.h, ctx, r.sess.ID); state.WorkersInFlight == 0 {
		t.Fatalf("workers in flight = 0 while %s is pending", job.ID)
	}
}

func TestImplementLifecycleSmokePathsForward(t *testing.T) {
	r := startImplementLifecycle(t)
	h, sess, dir := r.h, r.sess, r.dir
	stage := &r.state.stage
	workerTaskFinishedCount := &r.state.workerTaskFinishedCount
	legFinishedCount := &r.state.legFinishedCount
	ctx := context.Background()

	// Dispatch and complete the first worker.
	start := time.Now()
	if _, err := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Build the stub and resolve any TODOs."); err != nil {
		testutil.FailErr(t, "user Prompt", err)
	}
	var pending []wire.WorkerTask
	testutil.WaitFor(t, "the worker task is pending", func() bool {
		var err error
		pending, err = h.Workers.Tasks.ListBySession(ctx, sess.ProjectID, sess.ID, wire.WorkerStatusPending)
		return err == nil && len(pending) == 1
	})
	if len(pending) != 1 {
		t.Fatalf("pending jobs = %d want 1", len(pending))
	}
	completeWorkerWrite(t, h, sess, pending[0], dir, "w1", "package main\n// TODO: resolve later\n", "Wrote main.go")

	// Wait for repair dispatch.
	testutil.WaitFor(t, "the second stage starts", func() bool { return stage.Load() >= 2 })

	t.Logf("stage 1 elapsed = %v", time.Since(start))

	// Complete repair and wait for closeout.
	stage2Start := time.Now()
	testutil.WaitFor(t, "a worker task is pending", func() bool {
		tasks, err := h.Workers.Tasks.ListBySession(ctx, sess.ProjectID, sess.ID, wire.WorkerStatusPending)
		return err == nil && len(tasks) >= 1
	})
	pending2, err := h.Workers.Tasks.ListBySession(ctx, sess.ProjectID, sess.ID, wire.WorkerStatusPending)
	testutil.FailErr(t, "ListBySession follow-up pending", err)
	if len(pending2) != 1 {
		t.Fatalf("follow-up pending jobs = %d want 1", len(pending2))
	}
	completeWorkerWrite(t, h, sess, pending2[0], dir, "w2", "package main\n", "Resolved TODO in main.go")

	// Drain the final coordinator wake.
	testutil.WaitFor(t, "the session is idle", func() bool {
		got, err := h.Store.Sessions.Get(ctx, sess.ID)
		return err == nil && got != nil && got.Status == wire.SessionStatusIdle
	})
	t.Logf("stage 2 elapsed = %v; workerTaskFinishedCount=%d legFinishedCount=%d",
		time.Since(stage2Start), workerTaskFinishedCount.Load(), legFinishedCount.Load())
	if workerTaskFinishedCount.Load()+legFinishedCount.Load() < 1 {
		t.Fatalf("expected at least one coordinator kick after worker terminals; worker=%d leg=%d",
			workerTaskFinishedCount.Load(), legFinishedCount.Load())
	}

	h.Sessions.Manager.Runner.Coordinator.CoordinatorLoop().Nudges.DrainPending(ctx, sess.ID)
	AssertSessionNotStuck(t, h, ctx, sess.ID)
}

// completeWorkerWrite lands one pending worker's write of main.go on the
// project tree and drains the queue so the coordinator sees the completion.
func completeWorkerWrite(t *testing.T, h *Harness, sess *wire.Session, job wire.WorkerTask, dir, callID, content, note string) {
	t.Helper()
	ctx := context.Background()
	child, err := h.Store.Sessions.CreateChild(ctx, sess, wire.SpawnChildRequest{AgentType: "implementer", Prompt: job.Prompt})
	testutil.FailErr(t, "CreateChild "+callID, err)
	testutil.FailErr(t, "SetChildSessionID "+callID, h.Workers.Queue.SetChildSessionID(ctx, job.ID, child.ID))
	testutil.FailErr(t, "AppendMessages child "+callID, h.Store.Transcript.AppendMessages(ctx, child.ID,
		wire.Message{
			Role: wire.MessageRoleAssistant,
			ToolCalls: []wire.ToolCall{{
				ID: callID, Name: "write",
				Args: map[string]any{"path": "main.go", "content": content},
			}},
		},
		completedWriteToolResult(callID, note),
	))
	_, _, err = h.Store.Evidence.CommitEvidenceToolOutput(ctx, child.ID, dir, "write", map[string]any{"path": "main.go", "content": content}, evidence.ToolOutput{Body: note}, "", nil)
	testutil.FailErr(t, "CommitEvidenceToolResult "+callID, err)
	testutil.FailErr(t, "DrainPendingWorkerJobs "+callID, DrainPendingWorkerJobs(ctx, h, sess.ProjectID, sess.ID))
	testutil.FailErr(t, "PromotePendingWriteOverlays "+callID, PromotePendingWriteOverlays(ctx, h, sess.ProjectID, sess.ID))
	h.Sessions.Manager.Runner.Coordinator.CoordinatorLoop().Nudges.DrainPending(ctx, sess.ID)
}

func completedWriteToolResult(toolCallID, content string) wire.Message {
	return wire.Message{
		Role: wire.MessageRoleTool,
		ToolResult: &wire.ToolResult{
			Tool: "write", ToolCallID: toolCallID, Content: content,
			FilesChanged: new(true),
		},
		Content: content,
	}
}

// The live loop starts only after this fixture has prepared its workflow.
type implementLifecycleLimits struct{ enabled atomic.Bool }

func (l *implementLifecycleLimits) SessionLimits(string) settings.SessionLimits {
	limits := settings.DefaultSessionLimits()
	enabled := l.enabled.Load()
	limits.CoordinatorLoop = &enabled
	return limits
}

// Two worker outcomes delivered through the drain each reach the coordinator
// transcript once, and the first one's follow-up queues exactly one more task.
func TestImplementLifecycleConsumesEachWorkerOutcomeOnce(t *testing.T) {
	r := startImplementLifecycle(t)
	ctx := context.Background()
	if _, err := r.h.Sessions.Manager.Submissions.Prompt(ctx, r.sess.ID, "Build the stub and resolve any TODOs."); err != nil {
		testutil.FailErr(t, "user Prompt", err)
	}
	first := r.awaitPendingWorker(t)
	completeWorkerWrite(t, r.h, r.sess, first, r.dir, "w1", "package main\n// TODO: resolve later\n", "Wrote main.go")
	second := r.awaitPendingWorker(t, first.ID)
	completeWorkerWrite(t, r.h, r.sess, second, r.dir, "w2", "package main\n", "Resolved TODO in main.go")
	r.awaitIdle(t)

	all, err := r.h.Workers.Tasks.ListBySession(ctx, r.sess.ProjectID, r.sess.ID)
	testutil.FailErr(t, "list session workers", err)
	if len(all) != 2 {
		t.Fatalf("session workers = %+v, want the two dispatched tasks", all)
	}
	delivered := map[string]int{}
	for _, msg := range mustMessages(t, r.h, ctx, r.sess.ID) {
		if msg.WorkerSummary != nil {
			delivered[msg.WorkerSummary.WorkerID]++
		}
	}
	if delivered[first.ID] != 1 || delivered[second.ID] != 1 {
		t.Fatalf("worker outcome deliveries = %v, want one each for %s and %s", delivered, first.ID, second.ID)
	}
}
