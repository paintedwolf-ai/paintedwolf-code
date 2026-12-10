package loopwake

import (
	"context"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"sync/atomic"
	"testing"
)

func TestWakeQueuedAfterExecutionReleaseStartsWithoutAnotherEvent(t *testing.T) {
	engine := NewLoopEngine()
	const id = "finishing-turn"
	var prompts atomic.Int32
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: id, Status: api.SessionStatusBusy}, nil
	}
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "work", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
	})
	finish := engine.Admission.BeginPromptExecution(t.Context(), id)
	defer finish()
	deps.QueueInform = func(context.Context, string, anchor.ID, anchor.Envelope) {
		// evaluate saw execution active, but the turn releases before the wake is queued.
		finish()
	}
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		prompts.Add(1)
		return &promptresult.Result{}, nil
	}
	engine.SetDeps(deps)
	engine.Nudges.Nudge(t.Context(), id, anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
	testutil.WaitFor(t, "the queued wake runs one prompt", func() bool { return prompts.Load() == 1 })
	engine.Turns.WaitForAsyncTurns(t.Context())
	if engine.Nudges.HasPendingLoopWakes(id) || prompts.Load() != 1 {
		t.Fatalf("wake settlement: pending=%v prompts=%d", engine.Nudges.HasPendingLoopWakes(id), prompts.Load())
	}
}

func TestExecutionReleaseCannotClearANewerOwner(t *testing.T) {
	engine := NewLoopEngine()
	first := engine.Admission.BeginPromptExecution(t.Context(), "owner")
	second := engine.Admission.BeginPromptExecution(t.Context(), "owner")
	defer second()
	first()
	if !engine.Admission.PromptExecutionActive("owner") {
		t.Fatal("earlier release cleared the newer execution owner")
	}
	second()
	if engine.Admission.PromptExecutionActive("owner") {
		t.Fatal("current owner did not release execution")
	}
}

func TestWorkerCycleTerminalDoesNotOccupyTheWorkerDuringHostPrompt(t *testing.T) {
	engine := NewLoopEngine()
	const id = "delivered-worker"
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: id, Status: api.SessionStatusBusy}, nil
	}
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "work", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
	})
	release := make(chan struct{})
	started := make(chan struct{})
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		close(started)
		<-release
		return &promptresult.Result{}, nil
	}
	engine.SetDeps(deps)
	engine.Nudges.enqueuePending(id, pendingLoopWake{wake: anchor.WorkerTaskFinished, seq: engine.Nudges.nudgeSeq.Add(1)})
	returned := make(chan struct{})
	go func() {
		engine.Cycles.OnWorkerCycleTerminal(t.Context(), id, "worker")
		close(returned)
	}()
	t.Cleanup(func() {
		close(release)
		<-returned
		engine.Turns.WaitForAsyncTurns(context.WithoutCancel(t.Context()))
	})
	select {
	case <-returned:
	case <-t.Context().Done():
		t.Fatal("worker delivery waited for the coordinator's model turn")
	}
	select {
	case <-started:
	case <-t.Context().Done():
		t.Fatal("acknowledged worker did not start its pending host turn")
	}
}
