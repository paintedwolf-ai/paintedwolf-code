package loopwake

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestWaitResumePostAckExcludesConcurrentSiblingWake reproduces the exact
// post-acknowledgement / pre-PromptExecutionBegin window (wait_deliveries.go:85,
// submissions/host_turn.go:66-80): once RunWaitResume calls delivery.Admitted()
// (removing waitWinner), a concurrent sibling WorkerTaskFinished nudge must
// defer while Turns.Active(sessionID) is true instead of admitting a duplicate
// PromptHostTurn before the wait-resume turn settles.
func TestWaitResumePostAckExcludesConcurrentSiblingWake(t *testing.T) {
	f := newQueuedWaitFixture(t)
	var resumes atomic.Int32
	var settled atomic.Bool
	admittedCh := make(chan struct{})
	releaseResumeCh := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseResumeCh:
		default:
			close(releaseResumeCh)
		}
	})

	f.deps.WorkerCycleIdle = func(context.Context, *api.Session, string) (bool, error) {
		return true, nil
	}
	f.deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason {
		if settled.Load() {
			return api.WakeReasonTurnSettled
		}
		return ""
	}
	f.deps.RunWaitResume = func(ctx context.Context, sessionID string, delivery WaitDelivery) (*promptresult.Result, error) {
		if err := delivery.Admitted(); err != nil {
			return nil, err
		}
		close(admittedCh)
		select {
		case <-releaseResumeCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		finish := f.loop.Admission.BeginPromptExecution(ctx, sessionID)
		resumes.Add(1)
		settled.Store(true)
		finish()
		return &promptresult.Result{}, nil
	}
	f.loop.SetDeps(f.deps)

	deadline := time.Now().Add(time.Hour)
	lease, err := f.store.Arm(t.Context(), awaitstore.Lease{
		SessionID:  "session",
		ProjectID:  testdbseed.DefaultProjectID,
		ToolCallID: "wait-workers",
		ProfileID:  "implement",
		Deadline:   deadline,
		Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerAllWorkersIdle)}},
	})
	testutil.FailErr(t, "arm all_workers_idle wait", err)
	f.lease = lease
	f.loop.Waits.EnterSleep(
		t.Context(), "session", deadline, "waiting for workers",
		[]WaitTrigger{WaitTriggerTimer, WaitTriggerAllWorkersIdle}, nil, SleepMoverHost,
	)
	f.loop.Waits.MarkWaitCalled("session")
	if f.loop.Waits.OnTurnComplete(t.Context(), "session", false) != UserTurnContinues {
		t.Fatal("wait settled the visible turn")
	}

	// Worker A resolves the wait_lease and enters RunWaitResume.
	f.loop.Nudges.NudgeAfterWorkerJobTerminal(
		t.Context(), "session", "job-a",
		anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{},
	)
	select {
	case <-admittedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for RunWaitResume to call delivery.Admitted()")
	}

	// Right here: waitWinner was deleted by delivery.Admitted() and
	// PromptExecutionActive is still false while RunWaitResume is in flight.
	// Neither a concurrent sibling NudgeAfterWorkerJobTerminal nor an explicit
	// synchronous DrainPending (as called by DrainPendingWorkerJobs /
	// Runtime.DrainLoopPending) may admit a duplicate PromptHostTurn.
	f.loop.Nudges.NudgeAfterWorkerJobTerminal(
		t.Context(), "session", "job-b",
		anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{},
	)
	f.loop.Nudges.DrainPending(t.Context(), "session")

	close(releaseResumeCh)
	f.loop.Turns.WaitForAsyncTurns(t.Context())
	f.loop.Nudges.DrainPending(t.Context(), "session")
	f.loop.Turns.WaitForAsyncTurns(t.Context())

	if resumes.Load() != 1 || f.prompts.Load() != 0 {
		t.Fatalf("duplicate wake admitted during post-ack RunWaitResume window: resumes=%d prompts=%d (want 1, 0)",
			resumes.Load(), f.prompts.Load())
	}
}
