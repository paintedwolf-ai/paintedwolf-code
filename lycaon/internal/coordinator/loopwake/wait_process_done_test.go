package loopwake

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDefaultSubscriptionsExcludeProcessDone(t *testing.T) {
	if hasWaitTriggerInSlice(DefaultCoordinatorWaitTriggers(true), WaitTriggerProcessDone) {
		t.Fatal("default wait set must not include process_done")
	}
}

func TestWaitEventMatchesProcessDoneRequiresSubscription(t *testing.T) {
	subscribed := []WaitTrigger{WaitTriggerTimer, WaitTriggerProcessDone}
	if !waitEventMatches(subscribed, waitMatchInput{Wake: anchor.ProcessFinished}) {
		t.Fatal("process_done nudge must wake a process_done subscription")
	}
	if waitEventMatches([]WaitTrigger{WaitTriggerTimer}, waitMatchInput{Wake: anchor.ProcessFinished}) {
		t.Fatal("process_done nudge must not wake without subscription")
	}
	if waitEventMatches(nil, waitMatchInput{Wake: anchor.ProcessFinished}) {
		t.Fatal("process_done nudge must not wake the default wait set")
	}
}

func TestNudgeProcessFinishedBreaksSubscribedSleepOnly(t *testing.T) {
	loop := NewLoopEngine()
	deps := loopDepsForTest()
	deps.GetSession = func(_ context.Context, sessionID string) (*api.Session, error) {
		return &api.Session{ID: sessionID, Status: api.SessionStatusIdle}, nil
	}
	loop.SetDeps(deps)
	deadline := time.Now().UTC().Add(10 * time.Minute)
	loop.Waits.EnterSleep(context.Background(), "proc-waiter", deadline, "waiting for command", []WaitTrigger{WaitTriggerTimer, WaitTriggerProcessDone}, nil, SleepMoverHost, SleepHoldExplicitWait)
	loop.Waits.EnterSleep(context.Background(), "worker-waiter", deadline, "waiting for workers", DefaultCoordinatorWaitTriggers(false), nil, SleepMoverHost, SleepHoldExplicitWait)

	loop.Nudges.NudgeProcessFinished(context.Background(), "proc-waiter", "handle-1", anchor.Envelope{})
	loop.Nudges.NudgeProcessFinished(context.Background(), "worker-waiter", "handle-1", anchor.Envelope{})

	if loop.Waits.IsSleeping("proc-waiter") {
		t.Fatal("process_done nudge must break a subscribed sleep")
	}
	if !loop.Waits.IsSleeping("worker-waiter") {
		t.Fatal("process_done nudge must not break an unsubscribed sleep")
	}
}

// Internal event-only parks do not arm a timer; the event owns their lifetime.
func TestProcessDoneOnlySleepSurvivesPastAdvisoryDeadline(t *testing.T) {
	loop := NewLoopEngine()
	deps := loopDepsForTest()
	deps.GetSession = func(_ context.Context, sessionID string) (*api.Session, error) {
		return &api.Session{ID: sessionID, Status: api.SessionStatusIdle}, nil
	}
	loop.SetDeps(deps)
	// The command remains live after its advisory deadline.
	past := time.Now().UTC().Add(-2 * time.Minute)
	loop.Waits.EnterSleep(
		context.Background(), "proc-waiter", past, "Wait for the test command to finish.",
		[]WaitTrigger{WaitTriggerProcessDone}, []string{"handle-1"}, SleepMoverHost, SleepHoldExplicitWait,
	)
	if !loop.Waits.IsSleeping("proc-waiter") {
		t.Fatal("process_done-only sleep must stay armed after the advisory wake_at")
	}
	if !loop.Waits.SessionSleepingOnProcess("proc-waiter", "handle-1") {
		t.Fatal("exact handle must still match after the advisory wake_at")
	}
	loop.Nudges.NudgeProcessFinished(context.Background(), "proc-waiter", "handle-1", anchor.Envelope{})
	if loop.Waits.IsSleeping("proc-waiter") {
		t.Fatal("process exit must break the event-only sleep")
	}
}

func TestNudgeProcessFinishedMatchesExactHandleSelection(t *testing.T) {
	loop := NewLoopEngine()
	deps := loopDepsForTest()
	deps.GetSession = func(_ context.Context, sessionID string) (*api.Session, error) {
		return &api.Session{ID: sessionID, Status: api.SessionStatusIdle}, nil
	}
	loop.SetDeps(deps)
	deadline := time.Now().UTC().Add(10 * time.Minute)
	loop.Waits.EnterSleep(
		context.Background(), "proc-waiter", deadline, "waiting for command",
		[]WaitTrigger{WaitTriggerTimer, WaitTriggerProcessDone}, []string{"wanted-handle"}, SleepMoverHost, SleepHoldExplicitWait,
	)

	loop.Nudges.NudgeProcessFinished(context.Background(), "proc-waiter", "other-handle", anchor.Envelope{})
	if !loop.Waits.IsSleeping("proc-waiter") {
		t.Fatal("a different command must not break an exact-handle wait")
	}
	loop.Nudges.NudgeProcessFinished(context.Background(), "proc-waiter", "wanted-handle", anchor.Envelope{})
	if loop.Waits.IsSleeping("proc-waiter") {
		t.Fatal("the selected command must break the exact-handle wait")
	}
}

func processCycleLoopDeps(running bool) LoopDeps {
	deps := idleWaitLoopDeps()
	deps.ProcessRunning = func(string, []string) bool { return running }
	deps.ProcessState = func(string, string) (bool, bool) { return true, running }
	return deps
}
