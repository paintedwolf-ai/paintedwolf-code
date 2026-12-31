package loopwake

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type queuedWaitFixture struct {
	loop    *LoopEngine
	store   *awaitstore.Store
	deps    LoopDeps
	lease   awaitstore.Lease
	prompts atomic.Int32
}

func newQueuedWaitFixture(t *testing.T) *queuedWaitFixture {
	t.Helper()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	f := &queuedWaitFixture{loop: NewLoopEngine(), store: &awaitstore.Store{DB: database}, deps: loopDepsForTest()}
	f.loop.Subscriptions.SetWaitStore(f.store)
	f.deps.GetSession = func(context.Context, string) (*api.Session, error) { return &api.Session{ID: "session"}, nil }
	f.deps.WorkflowSource = workflowFixturePorts(StubLoopWF{run: &api.WorkflowRun{ID: "run", Revision: 5, CurrentPhase: "work", Status: api.WorkflowRunStatusRunning}})
	f.deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) (api.WakeReason, error) { return "", nil }
	f.deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		f.prompts.Add(1)
		return &promptresult.Result{}, nil
	}
	f.loop.SetDeps(f.deps)
	t.Cleanup(func() { f.loop.ForgetSession(context.Background(), "session") })
	return f
}

func (f *queuedWaitFixture) arm(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(time.Hour)
	lease, err := f.store.Arm(t.Context(), awaitstore.Lease{
		SessionID: "session", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "wait-call", ProfileID: "implement", Deadline: deadline,
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"target"}}},
	})
	testutil.FailErr(t, "arm wait", err)
	f.lease = lease
	f.loop.Waits.EnterSleep(t.Context(), "session", deadline, "command", []WaitTrigger{WaitTriggerTimer, WaitTriggerProcessDone}, []string{"target"}, SleepMoverHost, SleepHoldExplicitWait)
	f.loop.Waits.MarkWaitCalled("session")
	if f.loop.Waits.OnTurnComplete(t.Context(), "session", UserTurnFacts()) != UserTurnContinues {
		t.Fatal("wait settled the visible turn")
	}
}

func (f *queuedWaitFixture) drain(t *testing.T, finish func()) {
	t.Helper()
	finish()
	f.loop.Turns.WaitForAsyncTurns(t.Context())
}

func TestQueuedStartupPhaseAlreadyObservedPreservesWait(t *testing.T) {
	f := newQueuedWaitFixture(t)
	finish := f.loop.Admission.BeginPromptExecution(t.Context(), "session")
	observe := f.loop.Observations.ObservePrompt(t.Context(), "session")
	// Startup advances during context assembly, after its sequence boundary.
	f.loop.Nudges.Nudge(t.Context(), "session", anchor.PhaseAdvanced, "", "", anchor.Envelope{})
	observe(inject.CoordinatorTurnFrame{WorkflowRevision: 5, RunContext: api.CoordinatorRunContext{RunID: "run"}})
	f.arm(t)
	f.drain(t, finish)
	if f.prompts.Load() != 0 || !f.loop.Waits.IsSleeping("session") || f.loop.Nudges.HasPendingLoopWakes("session") {
		t.Fatalf("startup replay: prompts=%d sleeping=%v pending=%v", f.prompts.Load(), f.loop.Waits.IsSleeping("session"), f.loop.Nudges.HasPendingLoopWakes("session"))
	}
	_, active, err := f.store.ForSession(t.Context(), "session")
	testutil.FailErr(t, "read preserved lease", err)
	if !active {
		t.Fatal("observed startup event interrupted the durable wait")
	}
}

func TestQueuedFreshPhaseInterruptsWaitBeforePrompt(t *testing.T) {
	for _, delivered := range []bool{false, true} {
		t.Run(map[bool]string{false: "failed model request", true: "older observed revision"}[delivered], func(t *testing.T) {
			f := newQueuedWaitFixture(t)
			finish := f.loop.Admission.BeginPromptExecution(t.Context(), "session")
			observe := f.loop.Observations.ObservePrompt(t.Context(), "session")
			f.loop.Nudges.Nudge(t.Context(), "session", anchor.PhaseAdvanced, "", "", anchor.Envelope{})
			if delivered {
				observe(inject.CoordinatorTurnFrame{WorkflowRevision: 4, RunContext: api.CoordinatorRunContext{RunID: "run"}})
			}
			f.arm(t)
			f.deps.RunPrompt = func(ctx context.Context, _ HostWakeActionableInput) (*promptresult.Result, error) {
				testutil.FailErr(t, "admit host turn", f.loop.Subscriptions.AdmitWakeTurn(ctx, "session", "fresh-phase-turn"))
				_, active, err := f.store.ForSession(ctx, "session")
				if active || f.loop.Waits.IsSleeping("session") || waitLeaseOpenForTest(f.loop.Waits, "session") {
					t.Error("prompt started with an active wait")
				}
				f.prompts.Add(1)
				return &promptresult.Result{}, err
			}
			f.loop.SetDeps(f.deps)
			f.drain(t, finish)
			var winner awaitstore.Condition
			var encoded string
			testutil.FailErr(t, "read durable superseding wake", f.store.DB.QueryRowContext(t.Context(), "SELECT winner_json FROM wait_leases WHERE id=? AND status='interrupted'", f.lease.ID).Scan(&encoded))
			testutil.FailErr(t, "decode superseding wake", json.Unmarshal([]byte(encoded), &winner))
			if winner.Handle != "fresh-phase-turn" || winner.Code != string(anchor.PhaseAdvanced) {
				t.Fatalf("superseding turn cause: %+v", winner)
			}
			if f.prompts.Load() != 1 {
				t.Fatalf("fresh phase prompts=%d, want 1", f.prompts.Load())
			}
		})
	}
}

func TestQueuedProcessEventsRetainHandlesAndSettleOnlyMatchingWait(t *testing.T) {
	f := newQueuedWaitFixture(t)
	finish := f.loop.Admission.BeginPromptExecution(t.Context(), "session")
	for _, handle := range []string{"unrelated", "target"} {
		f.loop.Nudges.Nudge(t.Context(), "session", anchor.ProcessFinished, "", handle, anchor.Envelope{})
	}
	// Observed completions still require wait-result delivery.
	f.loop.Observations.ObservePrompt(t.Context(), "session")(inject.CoordinatorTurnFrame{})
	f.arm(t)
	f.deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) (api.WakeReason, error) {
		return api.WakeReasonNonActionable, nil
	}
	f.deps.WorkflowSource = workflowFixturePorts(closedBatchLoopWF(3))
	f.deps.ParentWorkerReading = busyParentReading
	var resumes atomic.Int32
	f.deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		if delivery.LeaseID != f.lease.ID || delivery.Condition.Kind != "process_done" {
			t.Errorf("wrong delivery: %+v", delivery)
		}
		resumes.Add(1)
		return &promptresult.Result{}, delivery.Admitted()
	}
	f.loop.SetDeps(f.deps)
	f.drain(t, finish)
	if f.prompts.Load() != 0 || resumes.Load() != 1 || f.loop.Waits.IsSleeping("session") {
		t.Fatalf("process routing: prompts=%d resumes=%d sleeping=%v", f.prompts.Load(), resumes.Load(), f.loop.Waits.IsSleeping("session"))
	}
}

func TestQueuedWakeRetainsDecisionAndBatchIdentity(t *testing.T) {
	f := newQueuedWaitFixture(t)
	owed := trackOwed(&f.deps)
	f.loop.SetDeps(f.deps)
	finish := f.loop.Admission.BeginPromptExecution(t.Context(), "session")
	env := anchor.Envelope{BatchSeq: 3, BatchSeqSet: true}
	env.WithWorkerDecision(api.WorkerDecisionRequest{WorkerID: "job", Question: "Choose scope"}, "fixer")
	owed.finish(t, f.loop, "session", OwedResult{Wake: anchor.WorkerTaskFinished, Subject: "job", Env: env, EndsWait: true, StartsTurn: true})
	pending, ok := f.loop.Nudges.sessionPendingQueue("session").peek()
	if !ok || pending.completingJobID != "job" || pending.legID != "job" || !pending.env.HasWorkerDecision() || pending.env.BatchSeq != 3 {
		t.Fatalf("queued wake lost its identity: %+v", pending)
	}
	f.drain(t, finish)
}

func TestWorkflowObservationDoesNotConsumeAnotherRun(t *testing.T) {
	f := newQueuedWaitFixture(t)
	observe := f.loop.Observations.ObservePrompt(t.Context(), "session")
	pending := pendingLoopWake{wake: anchor.PhaseAdvanced, seq: f.loop.Nudges.nudgeSeq.Add(1), runID: "run", entryID: 5}
	_ = observe(inject.CoordinatorTurnFrame{WorkflowEntryID: 100, WorkflowRevision: 100, RunContext: api.CoordinatorRunContext{RunID: "another-run"}})
	if f.loop.Observations.wakeConsumed(t.Context(), "session", pending) {
		t.Fatal("a different workflow run consumed the wake")
	}
}

func TestWorkflowObservationConsumesMatchingOrNewerVisitAndRejectsEarlierAtHigherRevision(t *testing.T) {
	for _, tc := range []struct {
		name  string
		frame inject.CoordinatorTurnFrame
		want  bool
	}{
		{
			name:  "matching entry consumes wake",
			frame: inject.CoordinatorTurnFrame{WorkflowEntryID: 5, WorkflowRevision: 5, RunContext: api.CoordinatorRunContext{RunID: "run"}},
			want:  true,
		},
		{
			name:  "newer entry consumes wake",
			frame: inject.CoordinatorTurnFrame{WorkflowEntryID: 6, WorkflowRevision: 6, RunContext: api.CoordinatorRunContext{RunID: "run"}},
			want:  true,
		},
		{
			name:  "earlier visit at higher revision does not consume wake",
			frame: inject.CoordinatorTurnFrame{WorkflowEntryID: 4, WorkflowRevision: 99, RunContext: api.CoordinatorRunContext{RunID: "run"}},
			want:  false,
		},
		{
			name:  "legacy fallback requires event revision",
			frame: inject.CoordinatorTurnFrame{WorkflowRevision: 4, RunContext: api.CoordinatorRunContext{RunID: "run"}},
			want:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQueuedWaitFixture(t)
			pending := pendingLoopWake{wake: anchor.PhaseAdvanced, seq: f.loop.Nudges.nudgeSeq.Add(1), runID: "run", entryID: 5}
			_ = f.loop.Observations.ObservePrompt(t.Context(), "session")(tc.frame)
			if got := f.loop.Observations.wakeConsumed(t.Context(), "session", pending); got != tc.want {
				t.Fatalf("wakeConsumed(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestWorkflowObservationRequiresTheEventRevisionEvenWhenQueuedBeforeCapture(t *testing.T) {
	f := newQueuedWaitFixture(t)
	pending := pendingLoopWake{wake: anchor.PhaseAdvanced, seq: f.loop.Nudges.nudgeSeq.Add(1), runID: "run", entryID: 5}
	_ = f.loop.Observations.ObservePrompt(t.Context(), "session")(inject.CoordinatorTurnFrame{WorkflowRevision: 4, RunContext: api.CoordinatorRunContext{RunID: "run"}})
	if f.loop.Observations.wakeConsumed(t.Context(), "session", pending) {
		t.Fatal("sequence order substituted for the required workflow revision")
	}
}

func TestObservedWakeStillDeliversUnconsumedGuidance(t *testing.T) {
	f := newQueuedWaitFixture(t)
	f.deps.HasQueuedKick = func(string, string) bool { return true }
	f.loop.SetDeps(f.deps)
	pending := pendingLoopWake{wake: anchor.PhaseAdvanced, inform: anchor.PhaseAdvanced, informHandled: true, seq: f.loop.Nudges.nudgeSeq.Add(1), runID: "run", entryID: 5}
	_ = f.loop.Observations.ObservePrompt(t.Context(), "session")(inject.CoordinatorTurnFrame{WorkflowEntryID: 5, WorkflowRevision: 5, RunContext: api.CoordinatorRunContext{RunID: "run"}})
	if f.loop.Observations.wakeConsumed(t.Context(), "session", pending) {
		t.Fatal("queued guidance was discarded with observed board facts")
	}
}

func TestPendingQueueRetryKeepsItsPositionWithoutDuplicatingEvent(t *testing.T) {
	queue := &sessionNudgeQueue{}
	first := pendingLoopWake{wake: anchor.ProcessFinished, seq: 1, legID: "first"}
	second := pendingLoopWake{wake: anchor.ProcessFinished, seq: 2, legID: "second"}
	queue.push(first)
	queue.push(second)
	retry, _ := queue.pop()
	queue.push(retry)
	queue.push(retry)
	for _, want := range []string{"first", "second"} {
		got, ok := queue.pop()
		if !ok || got.legID != want {
			t.Fatalf("retried queue got %+v, want %s", got, want)
		}
	}
	if _, ok := queue.pop(); ok {
		t.Fatal("retry duplicated the event")
	}
}

func TestDeferredGuidanceIsQueuedBeforeObservationCanRetireItsWake(t *testing.T) {
	f := newQueuedWaitFixture(t)
	var informs atomic.Int32
	var queued atomic.Bool
	f.deps.QueueInform = func(context.Context, string, anchor.ID, anchor.Envelope) { informs.Add(1); queued.Store(true) }
	f.deps.HasQueuedKick = func(string, string) bool { return queued.Load() }
	f.deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		queued.Store(false)
		f.prompts.Add(1)
		return &promptresult.Result{}, nil
	}
	f.loop.SetDeps(f.deps)
	f.loop.Nudges.deferNudge(t.Context(), "session", pendingLoopWake{wake: anchor.PhaseAdvanced, inform: anchor.PhaseAdvanced})
	f.loop.Observations.ObservePrompt(t.Context(), "session")(inject.CoordinatorTurnFrame{})
	f.loop.Nudges.flushDeferredNudges(t.Context(), "session")
	f.loop.Turns.WaitForAsyncTurns(t.Context())
	if informs.Load() != 1 || f.prompts.Load() != 1 {
		t.Fatalf("guidance=%d prompts=%d", informs.Load(), f.prompts.Load())
	}
}

func TestQueueAdmissionPreventsPrematureUserTurnSettlement(t *testing.T) {
	f := newQueuedWaitFixture(t)
	// An entry has left the queue, but its admission decision is still in flight.
	f.loop.Nudges.pendingDrain.Store("session", struct{}{})
	if !f.loop.Nudges.HasPendingLoopWakes("session") {
		t.Fatal("admission was reported as quiescent")
	}
	release, claimed := f.loop.Turns.BeginUserTurnSettlement(t.Context(), "session")
	if claimed {
		release()
		t.Fatal("user turn settled while queue admission was in flight")
	}
	f.loop.Nudges.pendingDrain.Delete("session")
	release, claimed = f.loop.Turns.BeginUserTurnSettlement(t.Context(), "session")
	if !claimed {
		t.Fatal("quiescent user turn could not settle")
	}
	release()
}

func TestMatchingWaitResultBypassesStaleBatchFilter(t *testing.T) {
	f := newQueuedWaitFixture(t)
	f.arm(t)
	f.deps.WorkflowSource = workflowFixturePorts(closedBatchLoopWF(3))
	f.deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) (api.WakeReason, error) {
		return api.WakeReasonNonActionable, nil
	}
	var resumes atomic.Int32
	f.deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		if delivery.LeaseID != f.lease.ID || delivery.Condition.Kind != "process_done" {
			t.Errorf("unexpected wait result: %+v", delivery)
		}
		resumes.Add(1)
		return &promptresult.Result{}, delivery.Admitted()
	}
	f.loop.SetDeps(f.deps)
	f.loop.Nudges.Nudge(t.Context(), "session", anchor.ProcessFinished, "", "target", anchor.Envelope{BatchSeq: 1, BatchSeqSet: true})
	f.loop.Turns.WaitForAsyncTurns(t.Context())
	if resumes.Load() != 1 || f.prompts.Load() != 0 || f.loop.Waits.IsSleeping("session") {
		t.Fatalf("stale-batch result: resumes=%d prompts=%d sleeping=%v", resumes.Load(), f.prompts.Load(), f.loop.Waits.IsSleeping("session"))
	}
}

func TestRefusedFreshPhaseLeavesParkedDeadline(t *testing.T) {
	f := newQueuedWaitFixture(t)
	finish := f.loop.Admission.BeginPromptExecution(t.Context(), "session")
	f.loop.Nudges.Nudge(t.Context(), "session", anchor.PhaseAdvanced, "", "", anchor.Envelope{})
	f.arm(t)
	f.deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		f.prompts.Add(1)
		return nil, errors.New("synthetic pre-admission refusal")
	}
	f.loop.SetDeps(f.deps)
	f.drain(t, finish)
	current, active, err := f.store.ForSession(t.Context(), "session")
	if f.prompts.Load() != 1 || err != nil || !active || current.ID != f.lease.ID || !current.Deadline.Equal(f.lease.Deadline) || !f.loop.Waits.IsSleeping("session") {
		t.Fatalf("refused wake lost deadline: active=%v calls=%d err=%v", active, f.prompts.Load(), err)
	}
}

// refuse makes the store fail an operation on waits until the returned call.
func (f *queuedWaitFixture) refuse(t *testing.T) (allow func()) {
	t.Helper()
	exec := func(ddl string) {
		_, err := f.store.DB.ExecContext(t.Context(), ddl)
		testutil.FailErr(t, "change what the store refuses", err)
	}
	exec(`CREATE TRIGGER refuse BEFORE UPDATE ON wait_leases BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	return func() { exec(`DROP TRIGGER refuse`) }
}

func (f *queuedWaitFixture) status(t *testing.T) string {
	t.Helper()
	var status string
	testutil.FailErr(t, "read the wait", f.store.DB.QueryRowContext(t.Context(), "SELECT status FROM wait_leases WHERE id=?", f.lease.ID).Scan(&status))
	return status
}

// An event that ends a chat's wait arrives once, however often the store refused it.
func TestAnEventReachesItsWaitAfterTheStoreRefusedIt(t *testing.T) {
	f := newQueuedWaitFixture(t)
	var resumes atomic.Int32
	f.deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		if delivery.LeaseID != f.lease.ID || delivery.Condition.Kind != "process_done" {
			t.Errorf("wrong delivery: %+v", delivery)
		}
		resumes.Add(1)
		return &promptresult.Result{}, delivery.Admitted()
	}
	f.loop.SetDeps(f.deps)
	f.arm(t)
	allow := f.refuse(t)
	f.loop.Nudges.Nudge(t.Context(), "session", anchor.ProcessFinished, "", "target", anchor.Envelope{})
	f.loop.Subscriptions.AskAgain(t.Context())
	if f.status(t) != "armed" || resumes.Load() != 0 {
		t.Fatal("the chat resumed on a wait the store still holds open")
	}
	allow()
	for range 2 {
		f.loop.Subscriptions.AskAgain(t.Context())
		f.loop.Turns.WaitForAsyncTurns(t.Context())
	}
	if f.status(t) != "resolved" || resumes.Load() != 1 {
		t.Fatalf("the wait is %s after %d resumes", f.status(t), resumes.Load())
	}
}

// A wait that cannot be read is not a wait that is not there.
func TestAnEventReachesItsWaitAfterTheStoreCouldNotReadIt(t *testing.T) {
	f := newQueuedWaitFixture(t)
	var resumes atomic.Int32
	f.deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		resumes.Add(1)
		return &promptresult.Result{}, delivery.Admitted()
	}
	f.loop.SetDeps(f.deps)
	f.arm(t)
	rename := func(from, to string) {
		_, err := f.store.DB.ExecContext(t.Context(), "ALTER TABLE "+from+" RENAME TO "+to)
		testutil.FailErr(t, "move the waits", err)
	}
	rename("wait_leases", "unreadable_waits")
	f.loop.Nudges.Nudge(t.Context(), "session", anchor.ProcessFinished, "", "target", anchor.Envelope{})
	f.loop.Subscriptions.AskAgain(t.Context())
	rename("unreadable_waits", "wait_leases")
	f.loop.Subscriptions.AskAgain(t.Context())
	f.loop.Turns.WaitForAsyncTurns(t.Context())
	if f.status(t) != "resolved" || resumes.Load() != 1 || f.prompts.Load() != 0 {
		t.Fatalf("the wait is %s after %d resumes and %d other turns", f.status(t), resumes.Load(), f.prompts.Load())
	}
}

// A turn that overtakes a wait runs although the store refuses to close the
// wait, and is not held by it when it ends.
func TestATurnOvertakesAWaitTheStoreCannotClose(t *testing.T) {
	f := newQueuedWaitFixture(t)
	finish := f.loop.Admission.BeginPromptExecution(t.Context(), "session")
	f.loop.Nudges.Nudge(t.Context(), "session", anchor.PhaseAdvanced, "", "", anchor.Envelope{})
	f.arm(t)
	allow := f.refuse(t)
	f.deps.RunPrompt = func(ctx context.Context, _ HostWakeActionableInput) (*promptresult.Result, error) {
		testutil.FailErr(t, "admit the turn", f.loop.Subscriptions.AdmitWakeTurn(ctx, "session", "turn"))
		f.prompts.Add(1)
		return &promptresult.Result{}, nil
	}
	f.loop.SetDeps(f.deps)
	f.drain(t, finish)
	held, err := f.loop.Waits.hasActiveCoordinatorLease(t.Context(), "session")
	testutil.FailErr(t, "read the session's wait", err)
	if f.prompts.Load() != 1 || held || f.status(t) != "armed" {
		t.Fatalf("%d turns ran, the overtaken wait holds the session: %v", f.prompts.Load(), held)
	}
	allow()
	f.loop.Subscriptions.AskAgain(t.Context())
	if f.status(t) != "interrupted" || f.loop.Waits.IsSleeping("session") {
		t.Fatalf("the overtaken wait is %s", f.status(t))
	}
}

// An ending read from the state of all workers holds only while they stay so.
func TestAHeldEndingIsDroppedOnceTheWorkersMovedOn(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(map[bool]string{false: "unchanged", true: "moved on"}[moved], func(t *testing.T) {
			f := newQueuedWaitFixture(t)
			f.arm(t)
			var answers []waitAnswer
			allow := f.refuse(t)
			_, held := f.loop.Subscriptions.end(t.Context(), &waitEnding{
				lease: f.lease, status: "resolved", winner: awaitstore.Condition{Kind: string(WaitTriggerAllWorkersIdle)},
				guard:   &awaitstore.ParentGenerationGuard{ParentSessionID: "session", Expected: parentGeneration(t, f.store)},
				settled: func(_ context.Context, answer waitAnswer) { answers = append(answers, answer) },
			})
			if !held || len(answers) != 0 {
				t.Fatalf("a refused ending was answered: %+v", answers)
			}
			if moved {
				_, err := f.store.DB.ExecContext(t.Context(), `UPDATE sessions SET worker_generation = worker_generation + 1 WHERE id = 'session'`)
				testutil.FailErr(t, "start another worker", err)
			}
			allow()
			f.loop.Subscriptions.AskAgain(t.Context())
			f.loop.Subscriptions.AskAgain(t.Context())
			if len(answers) != 1 || answers[0].won == moved || answers[0].stale != moved || !answers[0].late {
				t.Fatalf("answers = %+v", answers)
			}
			if want := map[bool]string{false: "resolved", true: "armed"}[moved]; f.status(t) != want {
				t.Fatalf("the wait is %s, want %s", f.status(t), want)
			}
		})
	}
}

func parentGeneration(t *testing.T, store *awaitstore.Store) int64 {
	t.Helper()
	tx, err := store.DB.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	defer func() { _ = tx.Rollback() }()
	generation, err := awaitstore.ParentGenerationFromTx(t.Context(), tx, "session")
	testutil.FailErr(t, "read the workers' generation", err)
	return generation
}
