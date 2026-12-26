package loopwake

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A wait names a worker, and a wake about a running worker names its job. Such
// a wake ends the wait on that worker, says which worker it was, and leaves a
// wait on another worker alone.
func TestWakeAboutARunningWorkerEndsTheWaitThatNamesIt(t *testing.T) {
	names := map[string]string{"job-auditor": "auditor", "job-builder": "builder"}
	wakes := map[string]struct {
		wake    func(l *Nudges, jobID string)
		outcome awaitstore.Outcome
	}{
		"round notice": {
			wake: func(l *Nudges, jobID string) {
				l.NudgeWorkerRoundNotice(context.Background(), "session", jobID, anchor.Envelope{WorkerRoundNotice: &kick.WorkerRoundNoticeFacts{JobID: jobID}})
			},
			outcome: awaitstore.OutcomeNotice,
		},
		"blocked prerequisite": {
			wake: func(l *Nudges, jobID string) {
				l.NudgeWorkerPrerequisiteBlocked(context.Background(), "session", jobID, anchor.Envelope{})
			},
			outcome: awaitstore.OutcomeNotice,
		},
		"message that needs a reply": {
			wake:    func(l *Nudges, jobID string) { l.NudgeWorkerMessage(context.Background(), "session", jobID) },
			outcome: awaitstore.OutcomeMessage,
		},
	}
	for name, tc := range wakes {
		for jobID, worker := range names {
			t.Run(name+" from "+worker, func(t *testing.T) {
				f := newQueuedWaitFixture(t)
				var mu sync.Mutex
				var delivered []awaitstore.Condition
				f.deps.WorkerName = func(_ context.Context, jobID string) string { return names[jobID] }
				f.deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
					mu.Lock()
					delivered = append(delivered, delivery.Condition)
					mu.Unlock()
					return &promptresult.Result{}, delivery.Admitted()
				}
				f.loop.SetDeps(f.deps)
				deadline := time.Now().Add(time.Hour)
				_, err := f.store.Arm(t.Context(), awaitstore.Lease{
					SessionID: "session", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "wait-auditor", ProfileID: "coordinator", Deadline: deadline,
					Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerNextWorkerDone), Handles: []string{"auditor"}}},
				})
				testutil.FailErr(t, "arm wait", err)
				f.loop.Waits.enterSleep(t.Context(), "session", sleepArm{
					until: deadline, reason: "auditor", triggers: []WaitTrigger{WaitTriggerTimer, WaitTriggerNextWorkerDone},
					workerHandles: []string{"auditor"}, mover: SleepMoverHost, holdKind: SleepHoldExplicitWait,
				})

				tc.wake(f.loop.Nudges, jobID)
				f.loop.Turns.WaitForAsyncTurns(t.Context())

				_, armed, err := f.store.ForSession(t.Context(), "session")
				testutil.FailErr(t, "read wait", err)
				mu.Lock()
				defer mu.Unlock()
				if worker != "auditor" {
					if !armed || len(delivered) != 0 {
						t.Fatalf("a wake about %s ended the wait on auditor: armed=%v delivered=%+v", worker, armed, delivered)
					}
					return
				}
				if armed || len(delivered) != 1 || delivered[0].Outcome != tc.outcome || !slices.Equal(delivered[0].Handles, []string{"auditor"}) {
					t.Fatalf("armed=%v delivered=%+v, want the wait ended once by auditor with %s", armed, delivered, tc.outcome)
				}
			})
		}
	}
}
