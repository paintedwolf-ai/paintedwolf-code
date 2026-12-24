package loopwake

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func closedBatchLoopWF(seq int) StubLoopWF {
	return StubLoopWF{
		run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		vars: map[string]any{
			"coordinator_batch": map[string]any{
				"phase": batch.PhaseClosed,
				"seq":   seq,
			},
		},
	}
}

func TestLoopSkipScheduledWhenBatchClosed(t *testing.T) {
	workspaceDir := t.TempDir()
	engine := NewLoopEngine()
	var prompts atomic.Int32
	var kicks atomic.Int32
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: "s1", Status: api.SessionStatusIdle, WorkspacePath: workspaceDir}, nil
	}
	deps.WorkflowSource = workflowFixturePorts(closedBatchLoopWF(2))
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		prompts.Add(1)
		return &promptresult.Result{}, nil
	}
	deps.QueueInform = func(_ context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) {
		kicks.Add(1)
	}
	deps.DropPendingKicksForBatchSeq = func(string, int) {}
	engine.SetDeps(deps)
	engine.Waits.EnterSleep(context.Background(), "s1", time.Now().UTC().Add(30*time.Minute), "wait", []WaitTrigger{WaitTriggerTimer}, nil, SleepMoverHost, SleepHoldExplicitWait)
	engine.Nudges.Nudge(context.Background(), "s1", anchor.WaitTimerFired, anchor.WaitTimerFired, "", anchor.Envelope{})
	engine.Turns.WaitForAsyncTurns(t.Context())
	if prompts.Load() != 0 {
		t.Fatalf("prompts = %d want 0 when batch closed", prompts.Load())
	}
	if kicks.Load() != 0 {
		t.Fatalf("kicks = %d want 0 when batch closed", kicks.Load())
	}
	triggers := waitSubscriptionForTest(engine.Subscriptions, "s1")
	for _, tr := range triggers {
		if tr == WaitTriggerTimer {
			t.Fatal("timer subscription should be disarmed when batch is closed")
		}
	}
}

func TestLoopDropScheduledWhenNonActionable(t *testing.T) {
	workspaceDir := t.TempDir()
	engine := NewLoopEngine()
	var prompts atomic.Int32
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: "s1", Status: api.SessionStatusIdle, WorkspacePath: workspaceDir}, nil
	}
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		vars: map[string]any{
			"coordinator_batch": map[string]any{
				"phase": batch.PhaseSynthesize,
				"seq":   1,
			},
		},
	})
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		prompts.Add(1)
		return &promptresult.Result{}, nil
	}
	deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) (api.WakeReason, error) {
		return api.WakeReasonNonActionable, nil
	}
	engine.SetDeps(deps)
	engine.Nudges.Nudge(context.Background(), "s1", anchor.WaitTimerFired, anchor.WaitTimerFired, "", anchor.Envelope{})
	engine.Turns.WaitForAsyncTurns(t.Context())
	if prompts.Load() != 0 {
		t.Fatalf("prompts = %d want 0 for non-actionable scheduled wake", prompts.Load())
	}
}

func TestLoopDropPhaseAdvanceWhenIntentAlreadySettled(t *testing.T) {
	workspaceDir := t.TempDir()
	engine := NewLoopEngine()
	var prompts atomic.Int32
	var kicks atomic.Int32
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "Tell me about this repo", Visibility: api.MessageVisibilityTranscript},
		{
			Role:       api.MessageRoleAssistant,
			Kind:       api.MessageKindCompletionReport,
			Content:    "Repository overview",
			Visibility: api.MessageVisibilityTranscript,
		},
	}
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: "s1", Status: api.SessionStatusIdle, WorkspacePath: workspaceDir}, nil
	}
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
	})
	deps.HostWakeActionable = BuildHostWakeActionable(HostWakeActionableDeps{
		GetMessages: func(context.Context, string) ([]api.Message, error) { return history, nil },
		GetSession: func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: "s1"}, nil
		},
		ImplementSessionState: func(context.Context, *api.Session) surface.ImplementSessionState {
			return surface.ImplementSessionState{}
		},
		ActiveRun: func(context.Context, string) (*api.WorkflowRun, error) {
			return &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning}, nil
		},
		// The entered worker-cycle phase is dormant until a worker event.
		WorkflowObligationsOpen: func(context.Context, string) (bool, error) { return false, nil },
	})
	deps.QueueInform = func(context.Context, string, anchor.ID, anchor.Envelope) {
		kicks.Add(1)
	}
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		prompts.Add(1)
		return &promptresult.Result{}, nil
	}
	engine.SetDeps(deps)

	engine.Nudges.Nudge(context.Background(), "s1", anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	engine.Turns.WaitForAsyncTurns(t.Context())
	if prompts.Load() != 0 {
		t.Fatalf("prompts = %d want 0 after settled intent", prompts.Load())
	}
	if kicks.Load() != 0 {
		t.Fatalf("phase kicks = %d want 0 without a model turn", kicks.Load())
	}
}

func TestLoopPhaseAdvanceKeepsNewWorkflowWorkActionable(t *testing.T) {
	workspaceDir := t.TempDir()
	engine := NewLoopEngine()
	var prompts atomic.Int32
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "Run the review workflow", Visibility: api.MessageVisibilityTranscript},
		{
			Role:       api.MessageRoleAssistant,
			Kind:       api.MessageKindCompletionReport,
			Content:    "Interim report",
			Visibility: api.MessageVisibilityTranscript,
		},
	}
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: "s1", Status: api.SessionStatusIdle, WorkspacePath: workspaceDir}, nil
	}
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "execute"},
	})
	deps.HostWakeActionable = BuildHostWakeActionable(HostWakeActionableDeps{
		GetMessages: func(context.Context, string) ([]api.Message, error) { return history, nil },
		GetSession: func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: "s1"}, nil
		},
		ImplementSessionState: func(context.Context, *api.Session) surface.ImplementSessionState {
			return surface.ImplementSessionState{}
		},
		ActiveRun: func(context.Context, string) (*api.WorkflowRun, error) {
			return &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning}, nil
		},
		WorkflowObligationsOpen: func(context.Context, string) (bool, error) { return true, nil },
	})
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		prompts.Add(1)
		return &promptresult.Result{}, nil
	}
	engine.SetDeps(deps)

	engine.Nudges.Nudge(context.Background(), "s1", anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	testutil.WaitFor(t, "the first prompt runs", func() bool { return prompts.Load() == 1 })
}

func TestLoopPhaseAdvanceStartsEnteredPhaseBeforeCloseout(t *testing.T) {
	workspaceDir := t.TempDir()
	engine := NewLoopEngine()
	var prompts atomic.Int32
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "Run the workflow", Visibility: api.MessageVisibilityTranscript},
	}
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: "s1", Status: api.SessionStatusIdle, WorkspacePath: workspaceDir}, nil
	}
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "review"},
	})
	deps.HostWakeActionable = BuildHostWakeActionable(HostWakeActionableDeps{
		GetMessages: func(context.Context, string) ([]api.Message, error) { return history, nil },
		GetSession: func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: "s1"}, nil
		},
		ImplementSessionState: func(context.Context, *api.Session) surface.ImplementSessionState {
			return surface.ImplementSessionState{}
		},
		ActiveRun: func(context.Context, string) (*api.WorkflowRun, error) {
			return &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning}, nil
		},
		WorkflowObligationsOpen: func(context.Context, string) (bool, error) { return false, nil },
	})
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		prompts.Add(1)
		return &promptresult.Result{}, nil
	}
	engine.SetDeps(deps)

	engine.Nudges.Nudge(context.Background(), "s1", anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	testutil.WaitFor(t, "the first prompt runs", func() bool { return prompts.Load() == 1 })
}

func TestLoopDropStaleBatchSeqWake(t *testing.T) {
	workspaceDir := t.TempDir()
	engine := NewLoopEngine()
	var prompts atomic.Int32
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: "s1", Status: api.SessionStatusIdle, WorkspacePath: workspaceDir}, nil
	}
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		vars: map[string]any{
			"coordinator_batch": map[string]any{
				"phase": batch.PhaseDispatch,
				"seq":   3,
			},
		},
	})
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		prompts.Add(1)
		return &promptresult.Result{}, nil
	}
	deps.DropPendingKicksBeforeBatchSeq = func(string, int) {}
	engine.SetDeps(deps)
	engine.Nudges.Nudge(
		context.Background(),
		"s1",
		anchor.WaitTimerFired,
		anchor.WaitTimerFired,
		"",
		anchor.Envelope{BatchSeq: 2, BatchSeqSet: true},
	)
	engine.Turns.WaitForAsyncTurns(t.Context())
	if prompts.Load() != 0 {
		t.Fatalf("prompts = %d want 0 for stale batch_seq wake", prompts.Load())
	}
}

func TestLoopScheduledDroppedDuringPromptExecution(t *testing.T) {
	workspaceDir := t.TempDir()
	engine := NewLoopEngine()
	var prompts atomic.Int32
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: "s1", Status: api.SessionStatusBusy, WorkspacePath: workspaceDir}, nil
	}
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
	})
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		prompts.Add(1)
		return &promptresult.Result{}, nil
	}
	engine.SetDeps(deps)
	finishExecution := engine.Admission.BeginPromptExecution(t.Context(), "s1")
	defer finishExecution()
	engine.Nudges.Nudge(context.Background(), "s1", anchor.WaitTimerFired, anchor.WaitTimerFired, "", anchor.Envelope{})
	engine.Turns.WaitForAsyncTurns(t.Context())
	if prompts.Load() != 0 {
		t.Fatalf("scheduled wake during prompt execution should drop, prompts = %d", prompts.Load())
	}
	if nudge, ok := engine.Nudges.sessionPendingQueue("s1").peek(); ok {
		t.Fatalf("scheduled wake should not enqueue pending, got %q", nudge.wake)
	}
}

func TestDisarmTimerBackstopRemovesTimerTrigger(t *testing.T) {
	engine := NewLoopEngine()
	engine.Waits.EnterSleep(context.Background(), "s1", time.Now().UTC().Add(time.Hour), "test", []WaitTrigger{
		WaitTriggerTimer,
		WaitTriggerAllWorkersIdle,
	}, nil, SleepMoverHost, SleepHoldExplicitWait)
	engine.Waits.DisarmTimerBackstop(t.Context(), "s1")
	triggers := waitSubscriptionForTest(engine.Subscriptions, "s1")
	for _, tr := range triggers {
		if tr == WaitTriggerTimer {
			t.Fatal("timer trigger should be removed after disarm")
		}
	}
	if len(triggers) != 1 || triggers[0] != WaitTriggerAllWorkersIdle {
		t.Fatalf("triggers = %v want [all_workers_idle]", triggers)
	}
}

func TestLoopScheduledRunsWhenObligationsOpenOnClosedBatch(t *testing.T) {
	workspaceDir := t.TempDir()
	// Open workflow obligations keep timer wakes actionable.
	engine := NewLoopEngine()
	var prompts atomic.Int32
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: "s1", Status: api.SessionStatusIdle, WorkspacePath: workspaceDir}, nil
	}
	deps.WorkflowSource = workflowFixturePorts(closedBatchLoopWF(2))
	deps.WorkflowObligationsOpen = func(context.Context, string) (bool, error) { return true, nil }
	deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) (api.WakeReason, error) {
		return api.WakeReasonNonActionable, nil
	}
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		prompts.Add(1)
		return &promptresult.Result{}, nil
	}
	engine.SetDeps(deps)
	engine.Waits.EnterSleep(context.Background(), "s1", time.Now().UTC().Add(30*time.Minute), "wait", []WaitTrigger{WaitTriggerTimer}, nil, SleepMoverHost, SleepHoldExplicitWait)
	engine.Nudges.Nudge(context.Background(), "s1", anchor.WaitTimerFired, anchor.WaitTimerFired, "", anchor.Envelope{})
	engine.Turns.WaitForAsyncTurns(t.Context())
	if prompts.Load() != 1 {
		t.Fatalf("prompts = %d want 1 for timer wake with open obligations", prompts.Load())
	}
}

// Distinct wake facts that arrive while a synthesis prompt is executing are
// consumed together by the one prompt that runs once execution ends.
func TestStackedWakeFactsAreConsumedByOneObservedPrompt(t *testing.T) {
	engine := NewLoopEngine()
	t.Cleanup(func() { engine.ForgetSession(context.Background(), "s1") })
	var prompts atomic.Int32
	sess := &api.Session{ID: "s1", Status: api.SessionStatusBusy, WorkspacePath: t.TempDir()}
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) { return sess, nil }
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "run-batch", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		vars: map[string]any{
			"coordinator_batch": map[string]any{
				"phase": batch.PhaseSynthesize,
				"seq":   2,
			},
		},
	})
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		engine.Observations.ObservePrompt(t.Context(), "s1")(inject.CoordinatorTurnFrame{})
		prompts.Add(1)
		return &promptresult.Result{}, nil
	}
	engine.SetDeps(deps)
	finishExecution := engine.Admission.BeginPromptExecution(t.Context(), "s1")
	for _, jobID := range []string{"implementation-job", "verifier-job"} {
		engine.Nudges.NudgeAfterWorkerJobTerminal(
			t.Context(), "s1", jobID, anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{},
		)
	}
	engine.Nudges.Nudge(context.Background(), "s1", anchor.WaitTimerFired, anchor.WaitTimerFired, "", anchor.Envelope{})
	if prompts.Load() != 0 {
		t.Fatalf("prompts = %d want 0 while session busy", prompts.Load())
	}
	if _, ok := engine.Nudges.Pending("s1"); !ok {
		t.Fatal("worker wake should defer while session busy")
	}
	finishExecution()
	engine.Turns.WaitForAsyncTurns(t.Context())
	if got := prompts.Load(); got != 1 {
		t.Fatalf("deferred worker wake prompts = %d want 1 after idle drain", got)
	}
	if engine.Nudges.HasPendingLoopWakes("s1") {
		t.Fatal("stacked wake facts remain pending after the prompt that observed them")
	}
}
