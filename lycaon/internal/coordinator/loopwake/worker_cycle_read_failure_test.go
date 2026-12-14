package loopwake

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestWorkerCycleReadFailureNeverTreatsCycleAsIdle(t *testing.T) {
	workspaceDir := t.TempDir()
	engine := NewLoopEngine()
	var prompts atomic.Int32
	var readFailed atomic.Bool
	readFailed.Store(true)
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: "s1", Status: api.SessionStatusIdle, WorkspacePath: workspaceDir}, nil
	}
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
	})
	deps.WorkerCycleIdle = func(context.Context, *api.Session, string) (bool, error) {
		if readFailed.Load() {
			return false, errors.New("worker queue read failed")
		}
		return true, nil
	}
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		prompts.Add(1)
		return &promptresult.Result{}, nil
	}
	engine.SetDeps(deps)

	if engine.Cycles.WorkerCycleIsIdle(context.Background(), "s1") {
		t.Fatal("failed worker cycle read must be unknown, never idle")
	}

	engine.Nudges.Nudge(context.Background(), "s1", anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	engine.Cycles.OnWorkerCycleTerminal(context.Background(), "s1", "")
	engine.Nudges.DrainPending(context.Background(), "s1")
	if got := prompts.Load(); got != 0 {
		t.Fatalf("prompts = %d want 0 while worker cycle read is failing", got)
	}

	// Once the read recovers, deferred work drains normally.
	readFailed.Store(false)
	engine.Cycles.OnWorkerCycleTerminal(context.Background(), "s1", "")
	engine.Nudges.DrainPending(context.Background(), "s1")
	testutil.WaitFor(t, "the loop runs a prompt after the read recovers", func() bool { return prompts.Load() >= 1 })
}

func TestWorkerCycleGenuinelyBusyStillDefers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workspaceDir := t.TempDir()
		engine := NewLoopEngine()
		var prompts atomic.Int32
		deps := loopDepsForTest()
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: "s1", Status: api.SessionStatusIdle, WorkspacePath: workspaceDir}, nil
		}
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		deps.WorkerCycleIdle = func(context.Context, *api.Session, string) (bool, error) {
			return false, nil
		}
		deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			return &promptresult.Result{}, nil
		}
		engine.SetDeps(deps)

		engine.Nudges.Nudge(context.Background(), "s1", anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
		engine.Nudges.DrainPending(context.Background(), "s1")
		synctest.Wait()

		if got := prompts.Load(); got != 0 {
			t.Fatalf("prompts = %d want 0 while workers are genuinely in flight", got)
		}
	})
}
