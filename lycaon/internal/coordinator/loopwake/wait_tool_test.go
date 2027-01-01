package loopwake

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestParkedCompletionEndsCycleUsesHostLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name       string
		completion *api.ToolCompletion
		want       bool
	}{
		{name: "parked wait", completion: &api.ToolCompletion{Operation: "wait", State: "parked", ResourceKind: "wait"}, want: true},
		{name: "parked command", completion: &api.ToolCompletion{Operation: "command", State: "parked", ResourceKind: "wait"}, want: true},
		{name: "missing completion"},
		{name: "parked elsewhere", completion: &api.ToolCompletion{Operation: "task", State: "parked", ResourceKind: "worker"}},
		{name: "satisfied", completion: &api.ToolCompletion{Operation: "wait", State: "satisfied", ResourceKind: "wait"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParkedCompletionEndsCycle(tc.completion); got != tc.want {
				t.Fatalf("ParkedCompletionEndsCycle() = %v want %v", got, tc.want)
			}
		})
	}
}

func TestUserPromptClearsInterruptedSleepAndPendingWake(t *testing.T) {
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(context.Background(), "s1") })
	interrupted := time.Now().UTC().Add(9 * time.Minute)
	loop.Nudges.enqueuePending("s1", pendingLoopWake{wake: anchor.WaitTimerFired, seq: loop.Nudges.nudgeSeq.Add(1)})
	loop.Waits.EnterSleep(context.Background(), "s1", interrupted, "waiting for workers", DefaultCoordinatorWaitTriggers(false), nil, SleepMoverHost, SleepHoldExplicitWait)
	loop.Waits.InterruptSleep(t.Context(), "s1")
	if _, ok := loop.Nudges.Pending("s1"); ok {
		t.Fatal("user interrupt must clear pending loop nudges")
	}
	if !interruptedUntilForTest(loop.Waits, "s1").IsZero() {
		t.Fatal("user interrupt must clear interrupted deadline")
	}
}

func TestBreakSleepStashesDeadlineOnlyForNudge(t *testing.T) {
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(context.Background(), "s1") })
	deadline := time.Now().UTC().Add(4 * time.Minute)
	loop.Waits.EnterSleep(context.Background(), "s1", deadline, "host cycle complete", DefaultCoordinatorWaitTriggers(false), nil, SleepMoverHost, SleepHoldExplicitWait)
	loop.Waits.BreakSleep(t.Context(), "s1", "user_prompt", false)
	if !interruptedUntilForTest(loop.Waits, "s1").IsZero() {
		t.Fatal("user prompt must not stash a deadline")
	}
	loop.Waits.EnterSleep(context.Background(), "s1", deadline, "host cycle complete", DefaultCoordinatorWaitTriggers(false), nil, SleepMoverHost, SleepHoldExplicitWait)
	loop.Waits.BreakSleep(t.Context(), "s1", "worker_task_finished", true)
	if got := interruptedUntilForTest(loop.Waits, "s1"); !got.Equal(deadline) {
		t.Fatalf("stashed deadline = %v want %v", got, deadline)
	}
}

func TestCapWaitDuration(t *testing.T) {
	maxWait := 3 * time.Hour
	for _, tc := range []struct {
		requested time.Duration
		want      time.Duration
	}{
		{requested: 0, want: DefaultWaitSeconds * time.Second},
		{requested: 5 * time.Second, want: 5 * time.Second},
		{requested: time.Millisecond, want: MinWaitSeconds * time.Second},
		{requested: 2 * time.Hour, want: 2 * time.Hour},
		{requested: 4 * time.Hour, want: maxWait},
	} {
		if got := CapWaitDuration(tc.requested, maxWait); got != tc.want {
			t.Fatalf("CapWaitDuration(%v) = %v want %v", tc.requested, got, tc.want)
		}
	}
}

func hasWaitTrigger(triggers []WaitTrigger, want WaitTrigger) bool {
	for _, trigger := range triggers {
		if trigger == want {
			return true
		}
	}
	return false
}

func idleWaitLoopDeps() LoopDeps {
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: "s1", Status: api.SessionStatusIdle}, nil
	}
	return deps
}

func busyWaitLoopDeps() LoopDeps {
	deps := idleWaitLoopDeps()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: "s1", Status: api.SessionStatusBusy}, nil
	}
	deps.ParentWorkerReading = busyParentReading
	return deps
}

// waitingLoopDeps is a session whose own turn has ended while the workers of
// its workflow run.
func waitingLoopDeps() LoopDeps {
	deps := idleWaitLoopDeps()
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
	})
	deps.ParentWorkerReading = busyParentReading
	return deps
}

func pendingAskIdleWaitLoopDeps() LoopDeps {
	deps := idleWaitLoopDeps()
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "run-1", SessionID: "s1", Status: api.WorkflowRunStatusRunning},
		vars: map[string]any{"user_feedback": map[string]any{
			"ask-1": map[string]any{"pending": true, "source": "coordinator_tool", "blocking": true},
		}},
	})
	return deps
}
