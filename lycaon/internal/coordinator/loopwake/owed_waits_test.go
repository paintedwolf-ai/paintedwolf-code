package loopwake

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// owedJobs is a session's settled jobs. Accounting for one leaves its row open
// but ends no wait and starts no turn.
type owedJobs struct {
	mu        sync.Mutex
	failures  int // reads that fail before one succeeds
	order     []string
	accounted map[string]bool
	resumed   []WaitDelivery
}

func (j *owedJobs) install(f *queuedWaitFixture) {
	j.accounted = map[string]bool{}
	f.deps.WorkerName = func(_ context.Context, jobID string) (string, error) { return "worker-" + jobID, nil }
	f.deps.ParentWorkerReading = busyParentReading
	f.deps.JobOwed = func(context.Context, string, string) (bool, error) { return true, nil }
	f.deps.OwedResults = func(context.Context, string) ([]OwedResult, error) {
		j.mu.Lock()
		defer j.mu.Unlock()
		if j.failures > 0 {
			j.failures--
			return nil, errors.New("store unavailable")
		}
		var owed []OwedResult
		for _, id := range j.order {
			owed = append(owed, OwedResult{Wake: anchor.WorkerTaskFinished, Subject: id, EndsWait: !j.accounted[id], StartsTurn: !j.accounted[id]})
		}
		return owed, nil
	}
	f.deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		f.prompts.Add(1)
		j.show()
		return &promptresult.Result{}, nil
	}
	f.deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		j.mu.Lock()
		j.resumed = append(j.resumed, delivery)
		j.mu.Unlock()
		j.show()
		return &promptresult.Result{}, delivery.Admitted()
	}
	f.loop.SetDeps(f.deps)
}

func (j *owedJobs) show() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.order = nil
}

func (j *owedJobs) set(change func()) {
	j.mu.Lock()
	defer j.mu.Unlock()
	change()
}

func (j *owedJobs) wakes() []WaitDelivery {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.resumed)
}

func (j *owedJobs) finish(t *testing.T, f *queuedWaitFixture, jobID string) {
	t.Helper()
	j.set(func() { j.order = append(j.order, jobID) })
	f.loop.Cycles.OnWorkerCycleTerminal(t.Context(), "session", jobID)
	f.loop.Owed.Ask(t.Context(), "session")
}

func (f *queuedWaitFixture) parkForWorker(t *testing.T, call string) {
	t.Helper()
	deadline := time.Now().Add(time.Hour)
	_, err := f.store.Arm(t.Context(), awaitstore.Lease{
		SessionID: "session", ProjectID: testdbseed.DefaultProjectID,
		ToolCallID: call, ProfileID: "coordinator", Deadline: deadline,
		Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerNextWorkerDone)}},
	})
	testutil.FailErr(t, "arm wait", err)
	f.loop.Waits.EnterSleep(t.Context(), "session", deadline, "worker",
		[]WaitTrigger{WaitTriggerTimer, WaitTriggerNextWorkerDone}, nil, SleepMoverHost, SleepHoldExplicitWait)
}

// A result the agent accounted for before its queued wake ran neither ends the
// next wait nor starts a turn.
func TestAccountedResultLeavesTheNextWaitParked(t *testing.T) {
	f := newQueuedWaitFixture(t)
	var jobs owedJobs
	jobs.install(f)
	finish := f.loop.Admission.BeginPromptExecution(t.Context(), "session")
	jobs.finish(t, f, "research")
	jobs.set(func() { jobs.accounted["research"] = true })
	f.parkForWorker(t, "wait-books")
	f.loop.Waits.MarkWaitCalled("session")
	if f.loop.Waits.OnTurnComplete(t.Context(), "session", UserTurnFacts()) != UserTurnContinues {
		t.Fatal("wait settled the visible turn")
	}
	f.drain(t, finish)
	if got := jobs.wakes(); len(got) != 0 || f.prompts.Load() != 0 || !f.loop.Waits.IsSleeping("session") {
		t.Fatalf("accounted result: wakes=%+v prompts=%d sleeping=%v", got, f.prompts.Load(), f.loop.Waits.IsSleeping("session"))
	}
	jobs.finish(t, f, "books")
	f.loop.Turns.WaitForAsyncTurns(t.Context())
	got := jobs.wakes()
	if len(got) != 1 || !slices.Equal(got[0].Condition.Handles, []string{"worker-books"}) {
		t.Fatalf("wakes = %+v, want one for the awaited worker", got)
	}
}

// Whatever order workers finish, are accounted for and are waited on, a wait
// never ends on an accounted result and no result ends two waits.
func TestWaitsEndOnlyOnUnaccountedResults(t *testing.T) {
	var endedWaits, heldBack int
	for seed := uint64(1); seed <= 60; seed++ {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, seed*31+7))
			f := newQueuedWaitFixture(t)
			var jobs owedJobs
			jobs.install(f)
			finished, parked := 0, false
			for step := range 18 {
				switch rng.IntN(3) {
				case 0:
					jobs.finish(t, f, fmt.Sprintf("job-%d", finished))
					finished++
				case 1:
					// Only an open turn can account for a result before its wake runs.
					if parked {
						continue
					}
					id := fmt.Sprintf("job-%d", finished)
					finished++
					finish := f.loop.Admission.BeginPromptExecution(t.Context(), "session")
					jobs.finish(t, f, id)
					jobs.set(func() { jobs.accounted[id] = true })
					heldBack++
					f.drain(t, finish)
				case 2:
					if !parked {
						f.parkForWorker(t, fmt.Sprintf("wait-%d", step))
						f.loop.Owed.Ask(t.Context(), "session")
					}
				}
				f.loop.Turns.WaitForAsyncTurns(t.Context())
				parked = f.loop.Waits.IsSleeping("session")
			}
			named := map[string]bool{}
			for _, wake := range jobs.wakes() {
				if len(wake.Condition.Handles) != 1 || named[wake.Condition.Handles[0]] {
					t.Fatalf("seed %d: wait ended on %+v after %v", seed, wake.Condition, named)
				}
				named[wake.Condition.Handles[0]] = true
				endedWaits++
			}
		})
	}
	if endedWaits == 0 || heldBack == 0 {
		t.Fatalf("generated orders ended %d waits and accounted for %d results", endedWaits, heldBack)
	}
}

// A read that fails neither ends the wait nor starts a turn, and the result it
// hid ends the wait once, with no further event.
func TestAFailedOwedReadIsAskedAgain(t *testing.T) {
	f := newQueuedWaitFixture(t)
	var jobs owedJobs
	jobs.install(f)
	f.parkForWorker(t, "wait-decision")
	jobs.set(func() { jobs.failures = 2 })
	jobs.finish(t, f, "asking")
	// The queue's passes: one more read fails, then the store answers.
	f.loop.Subscriptions.AskAgain(t.Context())
	f.loop.Subscriptions.AskAgain(t.Context())
	testutil.WaitFor(t, "the wait ends after the read recovers", func() bool { return len(jobs.wakes()) > 0 })
	f.loop.Turns.WaitForAsyncTurns(t.Context())
	if got := jobs.wakes(); len(got) != 1 || !slices.Equal(got[0].Condition.Handles, []string{"worker-asking"}) || f.prompts.Load() != 0 {
		t.Fatalf("after two failed reads: wakes=%+v prompts=%d", got, f.prompts.Load())
	}
}
