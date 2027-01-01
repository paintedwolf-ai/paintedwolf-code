package loopwake

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
)

// takeUpCompletionWait has loop take up a stored wait for the end of command-1.
func takeUpCompletionWait(t *testing.T, loop *LoopEngine, store *awaitstore.Store) {
	t.Helper()
	takeUpLease(t, loop, store, awaitstore.Lease{
		SessionID: "s1", UntilComplete: true, Deadline: time.Now().UTC().Add(10 * time.Minute),
		Conditions: []awaitstore.Condition{waitOn(WaitTriggerProcessDone, "command-1")},
	})
}

func completionWaitFixture(t *testing.T) (*LoopEngine, *awaitstore.Store) {
	t.Helper()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "s1", testdbseed.DefaultProjectID)
	store := &awaitstore.Store{DB: database}
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(context.Background(), "s1") })
	deps := processCycleLoopDeps(true)
	deps.ProcessState = func(sessionID, handle string) (bool, bool) {
		return sessionID == "s1" && handle == "command-1", true
	}
	deps.ProcessSubject = func(sessionID, handle string) string {
		if sessionID == "s1" && handle == "command-1" {
			return "node @scratch/ai-test.js"
		}
		return ""
	}
	loop.SetDeps(deps)
	loop.Subscriptions.SetWaitStore(store)
	return loop, store
}

func TestCompletionWaitTimerBackstopSettlesHungProcess(t *testing.T) {
	loop, store := completionWaitFixture(t)
	deps := loopDepsSnapshotForTest(loop)
	var timedOut atomic.Int32
	deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		if delivery.Condition.Kind != "timer" || delivery.Condition.Outcome != "timed_out" {
			t.Errorf("unexpected timer backstop delivery: %+v", delivery.Condition)
		}
		if err := delivery.Admitted(); err != nil {
			return nil, err
		}
		timedOut.Add(1)
		return &promptresult.Result{}, nil
	}
	loop.SetDeps(deps)
	_, err := store.Arm(t.Context(), awaitstore.Lease{
		SessionID: "s1", ProjectID: testdbseed.DefaultProjectID, UntilComplete: true,
		Deadline:   time.Now().UTC().Add(15 * time.Millisecond),
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"command-1"}}},
	})
	testutil.FailErr(t, "arm completion wait with short deadline", err)
	testutil.FailErr(t, "recover completion wait", RecoverWaitLeases(t.Context(), loop.Subscriptions, store))
	testutil.WaitFor(t, "the wait timer settles the process", func() bool { return timedOut.Load() == 1 })
	loop.Turns.WaitForAsyncTurns(t.Context())
	if loop.Waits.IsSleeping("s1") {
		t.Fatal("timer backstop left hung completion wait sleeping")
	}
}

func completionSleepState(loop *LoopEngine, sessionID string) (untilComplete, hasTimer bool, until time.Time) {
	state := loop.Waits.sleep.state(sessionID)
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.untilComplete, state.timer != nil, state.until
}

func TestRecoveredBoundedCompletionWaitKeepsMode(t *testing.T) {
	loop, store := completionWaitFixture(t)
	_, err := store.Arm(t.Context(), awaitstore.Lease{SessionID: "s1", ProjectID: testdbseed.DefaultProjectID,
		UntilComplete: true, Deadline: time.Now().UTC().Add(10 * time.Minute),
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"command-1"}}}})
	testutil.FailErr(t, "persist bounded completion wait", err)
	testutil.FailErr(t, "recover bounded completion wait", RecoverWaitLeases(t.Context(), loop.Subscriptions, store))
	if untilComplete, hasTimer, until := completionSleepState(loop, "s1"); !untilComplete || !hasTimer || until.IsZero() {
		t.Fatalf("recovered state: untilComplete=%v timer=%v until=%v", untilComplete, hasTimer, until)
	}
}

func TestRecoveryKeepsAStoppedChatAwakeWhoseStopCannotBeSettled(t *testing.T) {
	loop, store := completionWaitFixture(t)
	testdbseed.InsertSession(t, store.DB, "s2", testdbseed.DefaultProjectID)
	t.Cleanup(func() { loop.ForgetSession(context.Background(), "s2") })
	watches := watch.NewStore(store.DB, nil, watch.ProjectRootAuthority(store.DB))
	loop.Subscriptions.SetWatchStore(watches)
	for _, session := range []string{"s1", "s2"} {
		_, err := store.Arm(t.Context(), awaitstore.Lease{SessionID: session, ProjectID: testdbseed.DefaultProjectID,
			Deadline: time.Now().UTC().Add(10 * time.Minute), Conditions: []awaitstore.Condition{{Kind: "timer"}}})
		testutil.FailErr(t, "arm wait of "+session, err)
	}
	testutil.FailErr(t, "stop s1", watches.FenceSessions(t.Context(), []string{"s1"}))
	_, err := store.DB.ExecContext(t.Context(), `CREATE TRIGGER keep_wait BEFORE UPDATE ON wait_leases WHEN OLD.session_id='s1'
		BEGIN SELECT RAISE(ABORT, 'wait cannot be ended'); END`)
	testutil.FailErr(t, "keep the wait of s1", err)

	items, fault := bootrecovery.SplitItems(RecoverWaitLeases(t.Context(), loop.Subscriptions, store))
	if fault != nil || len(items) != 1 || items[0].ID != "s1" {
		t.Fatalf("unsettled = %v, fault = %v, want the stopped chat alone", items, fault)
	}
	if loop.Waits.IsSleeping("s1") {
		t.Error("the stopped chat waits again")
	}
	if !loop.Waits.IsSleeping("s2") {
		t.Error("the other chat lost its wait")
	}
}

func TestSkipRearmKeepsCompletionMode(t *testing.T) {
	loop, store := completionWaitFixture(t)
	takeUpCompletionWait(t, loop, store)
	loop.Waits.rearmSleepAfterSkip(t.Context(), "s1")
	if untilComplete, hasTimer, until := completionSleepState(loop, "s1"); !untilComplete || !hasTimer || until.IsZero() {
		t.Fatalf("skip re-arm changed completion mode: untilComplete=%v timer=%v until=%v", untilComplete, hasTimer, until)
	}
}

func TestCompletionWaitDeliversTerminalOrLostProcessOnce(t *testing.T) {
	for _, event := range []string{"exit", "during-arm", "recovery"} {
		t.Run(event, func(t *testing.T) {
			loop, store := completionWaitFixture(t)
			deps := loopDepsSnapshotForTest(loop)
			var deliveries atomic.Int32
			deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
				if event == "recovery" && delivery.Condition.Outcome != "unavailable" {
					t.Errorf("lost process winner = %+v", delivery.Condition)
				}
				if err := delivery.Admitted(); err != nil {
					return nil, err
				}
				deliveries.Add(1)
				return &promptresult.Result{}, nil
			}
			if event == "during-arm" {
				var exited atomic.Bool
				deps.ProcessState = func(string, string) (bool, bool) { return true, !exited.Load() }
				deps.PublishWaitLease = func(_ context.Context, _ string, lease WaitLease) {
					if lease.Active {
						exited.Store(true)
					}
				}
			}
			loop.SetDeps(deps)
			if event == "recovery" {
				_, err := store.Arm(t.Context(), awaitstore.Lease{SessionID: "s1", ProjectID: testdbseed.DefaultProjectID, UntilComplete: true,
					Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"command-1"}}}})
				testutil.FailErr(t, "persist wait before restart", err)
			} else {
				takeUpCompletionWait(t, loop, store)
			}
			switch event {
			case "exit":
				loop.Nudges.NudgeProcessFinished(t.Context(), "s1", "unrelated", anchor.Envelope{})
				if !loop.Waits.IsSleeping("s1") {
					t.Fatal("unrelated process ended wait")
				}
				loop.Nudges.NudgeProcessFinished(t.Context(), "s1", "command-1", anchor.Envelope{})
			case "recovery":
				deps.ProcessState = func(string, string) (bool, bool) { return false, false }
				loop.SetDeps(deps)
				testutil.FailErr(t, "recover lost process wait", RecoverWaitLeases(t.Context(), loop.Subscriptions, store))
			}
			testutil.WaitFor(t, "the wait is delivered once", func() bool { return deliveries.Load() == 1 })
			loop.Turns.WaitForAsyncTurns(t.Context())
			if loop.Waits.IsSleeping("s1") {
				t.Fatal("terminal process left agent sleeping")
			}
			testutil.FailErr(t, "recover delivered completion", RecoverWaitLeases(t.Context(), loop.Subscriptions, store))
			loop.Turns.WaitForAsyncTurns(t.Context())
			if deliveries.Load() != 1 {
				t.Fatalf("completion delivered %d times", deliveries.Load())
			}
		})
	}
}

func TestCompletionWaitReconciliationKeepsLiveProcessParked(t *testing.T) {
	loop, store := completionWaitFixture(t)
	takeUpCompletionWait(t, loop, store)
	lease, found, err := store.ForSession(t.Context(), "s1")
	testutil.FailErr(t, "read live process wait", err)
	if !found {
		t.Fatal("live process wait missing")
	}
	if done := reconcileWaitConditions(t.Context(), loop.Subscriptions, store, lease); done || !loop.Waits.IsSleeping("s1") {
		t.Fatal("host liveness check ended a live process wait")
	}
	loop.Waits.InterruptSleep(t.Context(), "s1")
	if done := reconcileWaitConditions(t.Context(), loop.Subscriptions, store, lease); !done {
		t.Fatal("interrupted wait left its host monitor active")
	}
	if loop.Nudges.HasPendingLoopWakes("s1") {
		t.Fatal("liveness check or interruption scheduled a model wake")
	}
}

// A next_worker_done wait that names task ids ignores other workers finishing.
func TestNextWorkerDoneWaitSelectsNamedTasks(t *testing.T) {
	stored := []awaitstore.Condition{waitOn(WaitTriggerNextWorkerDone, "job-2")}
	triggers, _ := triggersFromConditions(stored)
	handles := conditionTargets(stored, WaitTriggerNextWorkerDone).filter()
	in := waitMatchInput{Wake: anchor.WorkerTaskFinished, CompletingJobID: "job-1", hasGeneration: true, WholeSet: workeroutcomes.WholeSetProjection{Known: true}, WorkerHandles: handles}
	if waitEventMatches(triggers, in) {
		t.Fatal("an unnamed worker woke the wait")
	}
	in.CompletingJobID = "job-2"
	condition, matched := waitConditionForWake(triggers, in)
	if !matched || condition.Kind != "next_worker_done" || len(condition.Handles) != 1 || condition.Handles[0] != "job-2" {
		t.Fatalf("named worker did not settle the wait: matched=%v condition=%+v", matched, condition)
	}
}
