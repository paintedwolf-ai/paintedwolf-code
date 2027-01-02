package loopwake

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestInterruptedWaitRetainedWhenSettleSaveFails(t *testing.T) {
	f := newParkFixture(t)
	call := f.park(t, "program-save-fail", "partial-result")
	_ = call

	// Close the underlying DB so SettleLease fails during interruption.
	if err := f.database.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	if accepted, err := f.loop.Subscriptions.interruptParkedProgram(t.Context(), parkSession, true); accepted != parkAcceptIgnored || err == nil {
		t.Fatalf("interruptParkedProgram = (%v, %v), want (ignored, error) on SettleLease failure", accepted, err)
	}
	if _, stillParked := f.loop.Subscriptions.parkedPrograms.Load(parkSession); !stillParked {
		t.Fatal("parked program was removed from parkedPrograms even though saving the interrupted wait failed")
	}
}

func TestOutdatedPhaseWakeDoesNotStopParkedProgram(t *testing.T) {
	f := newParkFixture(t)
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: parkSession, Status: api.SessionStatusIdle}, nil
	}
	deps.HostWakeActionable = func(_ context.Context, in HostWakeActionableInput) api.WakeReason {
		if in.Wake == anchor.PhaseEntered {
			return api.WakeReasonNonActionable
		}
		return ""
	}
	f.loop.SetDeps(deps)

	call := f.park(t, "program-phase-stale", "interrupted-output")
	leaseID := call.parked.LeaseID()

	// Deliver an outdated phase-entered wake; it must be skipped without interrupting the parked program.
	f.loop.Nudges.deliverNudge(t.Context(), parkSession, pendingLoopWake{
		wake:   anchor.PhaseEntered,
		inform: anchor.PhaseEntered,
		env:    anchor.Envelope{},
	})

	select {
	case <-call.interrupted:
		t.Fatal("outdated phase event interrupted a running parked program")
	default:
	}
	if _, stillParked := f.loop.Subscriptions.parkedPrograms.Load(parkSession); !stillParked {
		t.Fatal("parked program was removed after outdated phase event")
	}
	status, _ := f.lease(t, leaseID)
	if status != "armed" {
		t.Fatalf("lease status = %q, want armed", status)
	}
}

func TestTransientSessionReadFailureRetriesWakeInsteadOfDropping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const id = "session-read-retry"
		engine := NewLoopEngine()
		deps := loopDepsForTest()

		var readAttempts atomic.Int32
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			if readAttempts.Add(1) == 1 {
				return nil, errors.New("transient sqlite busy")
			}
			return &api.Session{ID: id, Status: api.SessionStatusIdle}, nil
		}
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason { return "" }

		var prompts atomic.Int32
		deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			return &promptresult.Result{}, nil
		}
		engine.SetDeps(deps)

		engine.Nudges.deliverNudge(ctx, id, pendingLoopWake{
			wake:   anchor.PhaseEntered,
			inform: anchor.PhaseEntered,
		})
		if prompts.Load() != 0 {
			t.Fatalf("prompts immediately after failed session read = %d, want 0", prompts.Load())
		}

		// Advance fake clock past read retry backoff; the wake must retry and run the prompt.
		time.Sleep(defaultReadRetryBaseDelay * 2)
		synctest.Wait()

		if prompts.Load() != 1 {
			t.Fatalf("prompts after transient session read retry = %d, want 1 (attempts=%d)", prompts.Load(), readAttempts.Load())
		}
	})
}

func TestWaitTimerDoesNotSettleNewerLease(t *testing.T) {
	f := newParkFixture(t)
	synctest.Test(t, func(t *testing.T) {
		defer f.loop.ForgetSession(context.Background(), parkSession)
		ctx := t.Context()

		firstLease, err := f.store.Arm(ctx, awaitstore.Lease{
			SessionID: parkSession, ProjectID: testdbseed.DefaultProjectID,
			ToolCallID: "call-first", Reason: "first wait",
			Deadline: time.Now().UTC().Add(50 * time.Millisecond),
		})
		testutil.FailErr(t, "arm first lease", err)
		f.loop.Waits.enterSleep(ctx, parkSession, sleepArm{
			until:    time.Now().UTC().Add(50 * time.Millisecond),
			reason:   "first wait",
			triggers: []WaitTrigger{WaitTriggerTimer},
			mover:    SleepMoverHost,
			holdKind: SleepHoldExplicitWait,
			leaseID:  firstLease.ID,
		})

		// First wait settles and a newer durable lease is armed before the stale timer fires.
		_, err = f.store.SettleLease(ctx, firstLease.ID, "resolved", awaitstore.Condition{Kind: "worker", Outcome: awaitstore.OutcomeSatisfied})
		testutil.FailErr(t, "settle first lease", err)
		secondLease, err := f.store.Arm(ctx, awaitstore.Lease{
			SessionID: parkSession, ProjectID: testdbseed.DefaultProjectID,
			ToolCallID: "call-second", Reason: "second wait",
			Deadline: time.Now().UTC().Add(time.Hour),
		})
		testutil.FailErr(t, "arm second lease", err)

		time.Sleep(100 * time.Millisecond)
		synctest.Wait()

		status, _ := f.lease(t, secondLease.ID)
		if status != "armed" {
			t.Fatalf("newer lease status = %q, want armed", status)
		}
	})
}

func TestDeferredWakeRunsAfterBusyTurnClearsDuringDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const id = "session-deferred-drain"
		engine := NewLoopEngine()
		deps := loopDepsForTest()
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: id, Status: api.SessionStatusIdle}, nil
		}
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason { return "" }

		// Simulate a busy/blocked turn that is active on runPromptSync's check (call 3)
		// and clears immediately before drainPending releases pendingDrain.
		var blockChecks atomic.Int32
		deps.HostTurnBlocked = func(context.Context, string) bool {
			return blockChecks.Add(1) == 3
		}
		var prompts atomic.Int32
		deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			return &promptresult.Result{}, nil
		}
		engine.SetDeps(deps)

		engine.Nudges.enqueuePending(id, pendingLoopWake{
			wake:   anchor.PhaseEntered,
			inform: anchor.PhaseEntered,
			seq:    engine.Nudges.nextSequence(),
		})
		engine.Nudges.schedulePendingDrain(ctx, id, false)
		synctest.Wait()

		if prompts.Load() != 1 {
			t.Fatalf("prompts after busy turn cleared during drain = %d, want 1", prompts.Load())
		}
	})
}

func TestPhaseWakeReadErrorRetriesInsteadOfDroppingWhileProgramParked(t *testing.T) {
	f := newParkFixture(t)
	synctest.Test(t, func(t *testing.T) {
		defer f.loop.ForgetSession(context.Background(), parkSession)
		ctx := t.Context()
		deps := loopDepsForTest()
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: parkSession, Status: api.SessionStatusIdle}, nil
		}
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		var checks atomic.Int32
		deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason {
			if checks.Add(1) == 1 {
				return api.WakeReasonLookupFailed
			}
			return ""
		}
		var prompts atomic.Int32
		deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			return &promptresult.Result{}, nil
		}
		f.loop.SetDeps(deps)

		call := f.park(t, "program-phase-read-err", "partial-result")
		f.loop.Nudges.deliverNudge(ctx, parkSession, pendingLoopWake{
			wake:   anchor.PhaseAdvanced,
			inform: anchor.PhaseAdvanced,
		})

		select {
		case <-call.interrupted:
			t.Fatal("read error interrupted parked program prematurely")
		default:
		}
		if prompts.Load() != 0 {
			t.Fatalf("prompts immediately after read error = %d, want 0", prompts.Load())
		}

		time.Sleep(defaultReadRetryBaseDelay * 2)
		synctest.Wait()

		if prompts.Load() != 1 {
			t.Fatalf("prompts after read retry = %d, want 1", prompts.Load())
		}
	})
}

func TestInterruptedProgramSettlesOnceAsInterruptedAfterSettleFailure(t *testing.T) {
	ctx := t.Context()
	f := newParkFixture(t)
	call := f.park(t, "program-interrupt-once", "partial-result")
	leaseID := call.parked.LeaseID()

	_, err := f.database.ExecContext(ctx, `
		CREATE TRIGGER fail_wait_lease_update
		BEFORE UPDATE ON wait_leases
		BEGIN
			SELECT RAISE(ABORT, 'injected settle failure');
		END;
	`)
	testutil.FailErr(t, "create fail trigger", err)

	// Interrupt runs the program's interrupt hook once, then fails to persist the lease.
	if accepted, err := f.loop.Subscriptions.interruptParkedProgram(ctx, parkSession, true); accepted != parkAcceptIgnored || err == nil {
		t.Fatalf("interruptParkedProgram = (%v, %v), want (ignored, error) on SettleLease failure", accepted, err)
	}
	<-call.interrupted

	// Drop the trigger so subsequent persistence succeeds, then let Settle race in.
	_, err = f.database.ExecContext(ctx, `DROP TRIGGER fail_wait_lease_update`)
	testutil.FailErr(t, "drop fail trigger", err)

	call.parked.Settle(ctx, "completed-after-interrupt", nil)

	status, winner := f.lease(t, leaseID)
	if status != "interrupted" {
		t.Fatalf("lease status = %q, want interrupted", status)
	}
	if winner.Outcome != awaitstore.OutcomeInterrupted || winner.Report != "partial-result" {
		t.Fatalf("winner = %+v, want interrupted with partial-result", winner)
	}
	select {
	case <-call.interrupted:
		t.Fatal("parked program interrupt hook ran more than once")
	default:
	}
}

func TestParkedProgramSettleFailureRetriesWakeInsteadOfDropping(t *testing.T) {
	f := newParkFixture(t)
	synctest.Test(t, func(t *testing.T) {
		defer f.loop.ForgetSession(context.Background(), parkSession)
		ctx := t.Context()
		deps := loopDepsForTest()
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: parkSession, Status: api.SessionStatusIdle}, nil
		}
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason { return "" }
		var prompts atomic.Int32
		deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			return &promptresult.Result{}, nil
		}
		f.loop.SetDeps(deps)

		call := f.park(t, "program-settle-retry", "partial-result")
		leaseID := call.parked.LeaseID()

		_, err := f.database.ExecContext(ctx, `
			CREATE TRIGGER fail_wait_lease_update_retry
			BEFORE UPDATE ON wait_leases
			BEGIN
				SELECT RAISE(ABORT, 'injected settle failure');
			END;
		`)
		testutil.FailErr(t, "create fail trigger", err)

		f.loop.Nudges.deliverNudge(ctx, parkSession, pendingLoopWake{
			wake:   anchor.PhaseAdvanced,
			inform: anchor.PhaseAdvanced,
		})
		select {
		case <-call.interrupted:
		default:
			t.Fatal("expected parked program to be interrupted on first delivery attempt")
		}
		if prompts.Load() != 0 {
			t.Fatalf("prompts while SettleLease failing = %d, want 0", prompts.Load())
		}

		_, err = f.database.ExecContext(ctx, `DROP TRIGGER fail_wait_lease_update_retry`)
		testutil.FailErr(t, "drop fail trigger", err)

		time.Sleep(defaultReadRetryBaseDelay * 2)
		synctest.Wait()

		if prompts.Load() != 1 {
			t.Fatalf("prompts after SettleLease recovery retry = %d, want 1", prompts.Load())
		}
		status, _ := f.lease(t, leaseID)
		if status != "interrupted" {
			t.Fatalf("lease status = %q, want interrupted", status)
		}
	})
}

func TestParkedProgramSleepDeadlineWakesOnceWithPartialResult(t *testing.T) {
	f := newParkFixture(t)
	synctest.Test(t, func(t *testing.T) {
		defer f.loop.ForgetSession(context.Background(), parkSession)
		ctx := t.Context()
		deps := loopDepsForTest()
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: parkSession, Status: api.SessionStatusIdle}, nil
		}
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason { return "" }
		var prompts atomic.Int32
		var received []awaitstore.Condition
		deps.RunPrompt = func(runCtx context.Context, _ HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			received = append(received, f.loop.Deliveries.TakeEndedWaits(runCtx, parkSession)...)
			return &promptresult.Result{}, nil
		}
		f.loop.SetDeps(deps)

		call := f.park(t, "program-sleep-deadline", "partial-result")
		f.loop.Waits.EnterSleep(ctx, parkSession, time.Now().UTC().Add(50*time.Millisecond), "deadline wait", []WaitTrigger{WaitTriggerTimer}, nil, SleepMoverHost, SleepHoldExplicitWait)

		time.Sleep(100 * time.Millisecond)
		synctest.Wait()

		select {
		case <-call.interrupted:
		default:
			t.Fatal("expected parked program to be interrupted when sleep deadline passed")
		}
		if prompts.Load() != 1 {
			t.Fatalf("prompts after parked program deadline = %d, want 1", prompts.Load())
		}
		if len(received) != 1 || received[0].Outcome != awaitstore.OutcomeInterrupted || received[0].Report != "partial-result" {
			t.Fatalf("received ended waits = %+v, want 1 interrupted wait with partial-result", received)
		}
	})
}

func TestWaitTimerRetriesAfterStoreFailureAndEndsWaitOnce(t *testing.T) {
	f := newParkFixture(t)
	synctest.Test(t, func(t *testing.T) {
		defer f.loop.ForgetSession(context.Background(), parkSession)
		ctx := t.Context()
		var resumes atomic.Int32
		deps := loopDepsForTest()
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: parkSession, Status: api.SessionStatusIdle}, nil
		}
		deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason { return "" }
		deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
			if err := delivery.Admitted(); err != nil {
				return nil, err
			}
			resumes.Add(1)
			return &promptresult.Result{}, nil
		}
		f.loop.SetDeps(deps)

		deadline := time.Now().UTC().Add(50 * time.Millisecond)
		lease, err := f.store.Arm(ctx, awaitstore.Lease{
			SessionID: parkSession, ProjectID: testdbseed.DefaultProjectID,
			ToolCallID: "call-timer-retry", Reason: "deadline wait",
			Deadline: deadline,
		})
		testutil.FailErr(t, "arm wait lease", err)
		f.loop.Waits.EnterSleep(ctx, parkSession, deadline, "deadline wait", []WaitTrigger{WaitTriggerTimer}, nil, SleepMoverHost, SleepHoldExplicitWait)

		_, err = f.database.ExecContext(ctx, `
			CREATE TRIGGER fail_wait_timer_settle
			BEFORE UPDATE ON wait_leases
			BEGIN
				SELECT RAISE(ABORT, 'injected timer settle failure');
			END;
		`)
		testutil.FailErr(t, "create fail trigger", err)

		time.Sleep(60 * time.Millisecond)
		synctest.Wait()

		status, _ := f.lease(t, lease.ID)
		if status != "armed" {
			t.Fatalf("lease status while store failing = %q, want armed", status)
		}
		if resumes.Load() != 0 {
			t.Fatalf("prompts while store failing = %d, want 0", resumes.Load())
		}

		_, err = f.database.ExecContext(ctx, `DROP TRIGGER fail_wait_timer_settle`)
		testutil.FailErr(t, "drop fail trigger", err)

		time.Sleep(defaultReadRetryBaseDelay * 2)
		synctest.Wait()

		status, winner := f.lease(t, lease.ID)
		if status != "timed_out" {
			t.Fatalf("lease status after store recovery = %q, want timed_out", status)
		}
		if winner.Outcome != awaitstore.OutcomeTimedOut {
			t.Fatalf("winner = %+v, want timed_out", winner)
		}
		if resumes.Load() != 1 {
			t.Fatalf("prompts after store recovery = %d, want 1", resumes.Load())
		}
	})
}

func TestUnsettledCompletionDeliveredToInterruptingUserTurnWithoutSecondTurn(t *testing.T) {
	f := newParkFixture(t)
	synctest.Test(t, func(t *testing.T) {
		defer f.loop.ForgetSession(context.Background(), parkSession)
		ctx := t.Context()
		var resumes atomic.Int32
		deps := loopDepsForTest()
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: parkSession, Status: api.SessionStatusIdle}, nil
		}
		deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason { return "" }
		deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
			if err := delivery.Admitted(); err != nil {
				return nil, err
			}
			resumes.Add(1)
			return &promptresult.Result{}, nil
		}
		f.loop.SetDeps(deps)

		call := f.park(t, "program-complete-then-user", "partial-result")
		leaseID := call.parked.LeaseID()

		_, err := f.database.ExecContext(ctx, `
			CREATE TRIGGER fail_completion_settle
			BEFORE UPDATE ON wait_leases
			BEGIN
				SELECT RAISE(ABORT, 'injected completion settle failure');
			END;
		`)
		testutil.FailErr(t, "create fail trigger", err)

		call.parked.Settle(ctx, "completed-result", nil)
		status, _ := f.lease(t, leaseID)
		if status != "armed" {
			t.Fatalf("lease status after failed completion save = %q, want armed", status)
		}

		_, err = f.database.ExecContext(ctx, `DROP TRIGGER fail_completion_settle`)
		testutil.FailErr(t, "drop fail trigger", err)

		f.loop.Waits.InterruptSleep(ctx, parkSession)
		synctest.Wait()

		ended := f.loop.Deliveries.TakeEndedWaits(ctx, parkSession)
		if len(ended) != 1 || ended[0].Outcome != awaitstore.OutcomeCompleted || ended[0].Report != "completed-result" {
			t.Fatalf("ended waits for user turn = %+v, want 1 completed wait with completed-result", ended)
		}
		if resumes.Load() != 0 {
			t.Fatalf("resume turns started = %d, want 0", resumes.Load())
		}
		status, winner := f.lease(t, leaseID)
		if status != "interrupted" {
			t.Fatalf("lease status = %q, want interrupted", status)
		}
		if winner.Outcome != awaitstore.OutcomeCompleted || winner.Report != "completed-result" {
			t.Fatalf("winner = %+v, want completed with completed-result", winner)
		}
		select {
		case <-call.interrupted:
			t.Fatal("interrupt hook should not run after completion was already recorded")
		default:
		}
	})
}

func TestTimerInterruptedProgramWakesOnceWhenSettlePersistsBeforeTimerRetry(t *testing.T) {
	f := newParkFixture(t)
	synctest.Test(t, func(t *testing.T) {
		defer f.loop.ForgetSession(context.Background(), parkSession)
		ctx := t.Context()
		deps := loopDepsForTest()
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: parkSession, Status: api.SessionStatusIdle}, nil
		}
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason { return "" }
		var prompts atomic.Int32
		var received []awaitstore.Condition
		deps.RunPrompt = func(runCtx context.Context, _ HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			received = append(received, f.loop.Deliveries.TakeEndedWaits(runCtx, parkSession)...)
			return &promptresult.Result{}, nil
		}
		f.loop.SetDeps(deps)

		call := f.park(t, "program-timer-settle-race", "partial-result")
		leaseID := call.parked.LeaseID()
		f.loop.Waits.EnterSleep(ctx, parkSession, time.Now().UTC().Add(50*time.Millisecond), "deadline wait", []WaitTrigger{WaitTriggerTimer}, nil, SleepMoverHost, SleepHoldExplicitWait)

		_, err := f.database.ExecContext(ctx, `
			CREATE TRIGGER fail_timer_interrupt_settle
			BEFORE UPDATE ON wait_leases
			BEGIN
				SELECT RAISE(ABORT, 'injected timer interrupt settle failure');
			END;
		`)
		testutil.FailErr(t, "create fail trigger", err)

		time.Sleep(60 * time.Millisecond)
		synctest.Wait()

		select {
		case <-call.interrupted:
		default:
			t.Fatal("expected parked program to be interrupted when timer fired")
		}
		if prompts.Load() != 0 {
			t.Fatalf("prompts while SettleLease failing = %d, want 0", prompts.Load())
		}
		status, _ := f.lease(t, leaseID)
		if status != "armed" {
			t.Fatalf("lease status while SettleLease failing = %q, want armed", status)
		}

		_, err = f.database.ExecContext(ctx, `DROP TRIGGER fail_timer_interrupt_settle`)
		testutil.FailErr(t, "drop fail trigger", err)

		// The program finishes before the timer retry fires and saves the stored interruption.
		call.parked.Settle(ctx, "late-completion", nil)
		synctest.Wait()

		// Let the deferred timer retry run as well; it must not wake a second time.
		time.Sleep(defaultReadRetryBaseDelay * 2)
		synctest.Wait()

		if prompts.Load() != 1 {
			t.Fatalf("prompts after Settle saved timer interruption and timer retried = %d, want 1", prompts.Load())
		}
		if len(received) != 1 || received[0].Outcome != awaitstore.OutcomeInterrupted || received[0].Report != "partial-result" {
			t.Fatalf("received ended waits = %+v, want 1 interrupted wait with partial-result", received)
		}
		status, winner := f.lease(t, leaseID)
		if status != "interrupted" {
			t.Fatalf("lease status = %q, want interrupted", status)
		}
		if winner.Outcome != awaitstore.OutcomeInterrupted || winner.Report != "partial-result" {
			t.Fatalf("winner = %+v, want interrupted with partial-result", winner)
		}
	})
}

func TestParkedProgramSelfCompletionRetriesAfterSettleFailure(t *testing.T) {
	f := newParkFixture(t)
	synctest.Test(t, func(t *testing.T) {
		defer f.loop.ForgetSession(context.Background(), parkSession)
		ctx := t.Context()
		var resumes atomic.Int32
		deps := loopDepsForTest()
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: parkSession, Status: api.SessionStatusIdle}, nil
		}
		deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason { return "" }
		deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
			if err := delivery.Admitted(); err != nil {
				return nil, err
			}
			resumes.Add(1)
			return &promptresult.Result{}, nil
		}
		f.loop.SetDeps(deps)

		call := f.park(t, "program-self-settle-retry", "partial-result")
		leaseID := call.parked.LeaseID()

		_, err := f.database.ExecContext(ctx, `
			CREATE TRIGGER fail_self_settle
			BEFORE UPDATE ON wait_leases
			BEGIN
				SELECT RAISE(ABORT, 'injected self settle failure');
			END;
		`)
		testutil.FailErr(t, "create fail trigger", err)

		call.parked.Settle(ctx, "completed-result", nil)
		synctest.Wait()

		status, _ := f.lease(t, leaseID)
		if status != "armed" {
			t.Fatalf("lease status while SettleLease failing = %q, want armed", status)
		}
		if resumes.Load() != 0 {
			t.Fatalf("resumes while SettleLease failing = %d, want 0", resumes.Load())
		}

		_, err = f.database.ExecContext(ctx, `DROP TRIGGER fail_self_settle`)
		testutil.FailErr(t, "drop fail trigger", err)

		time.Sleep(defaultReadRetryBaseDelay * 2)
		synctest.Wait()

		status, winner := f.lease(t, leaseID)
		if status != "resolved" {
			t.Fatalf("lease status after retry = %q, want resolved", status)
		}
		if winner.Outcome != awaitstore.OutcomeCompleted || winner.Report != "completed-result" {
			t.Fatalf("winner = %+v, want completed with completed-result", winner)
		}
		if resumes.Load() != 1 {
			t.Fatalf("resumes after retry = %d, want 1", resumes.Load())
		}
	})
}

func TestFailedLeaseLookupTimerMatchesDeadlineOnlyAndSkipsNewerWaits(t *testing.T) {
	f := newParkFixture(t)
	ctx := t.Context()
	timerDeadline := time.Now().UTC().Add(50 * time.Millisecond)

	// 1. No active wait in the store: still wakes so an unpersisted wait never stays asleep.
	shouldWake, err := f.loop.Waits.settleExpiredTimer(ctx, parkSession, "", true, timerDeadline)
	testutil.FailErr(t, "settleExpiredTimer with no active wait", err)
	if !shouldWake {
		t.Fatal("settleExpiredTimer with no active wait = false, want true")
	}

	// 2. A newer wait with a different deadline is left alone.
	newerLease, err := f.store.Arm(ctx, awaitstore.Lease{
		SessionID: parkSession, ProjectID: testdbseed.DefaultProjectID,
		ToolCallID: "call-newer-wait", Reason: "newer wait",
		Deadline: timerDeadline.Add(time.Hour),
	})
	testutil.FailErr(t, "arm newer lease", err)

	shouldWake, err = f.loop.Waits.settleExpiredTimer(ctx, parkSession, "", true, timerDeadline)
	testutil.FailErr(t, "settleExpiredTimer against newer wait", err)
	if shouldWake {
		t.Fatal("settleExpiredTimer against newer wait = true, want false")
	}
	status, _ := f.lease(t, newerLease.ID)
	if status != "armed" {
		t.Fatalf("newer lease status = %q, want armed", status)
	}

	_, err = f.store.SettleLease(ctx, newerLease.ID, "resolved", awaitstore.Condition{Kind: "worker", Outcome: awaitstore.OutcomeSatisfied})
	testutil.FailErr(t, "settle newer lease", err)

	// 3. A newer parked program (which has no deadline) is not interrupted.
	call := f.park(t, "program-newer-parked", "partial-result")
	parkedLeaseID := call.parked.LeaseID()

	shouldWake, err = f.loop.Waits.settleExpiredTimer(ctx, parkSession, "", true, timerDeadline)
	testutil.FailErr(t, "settleExpiredTimer against newer parked program", err)
	if shouldWake {
		t.Fatal("settleExpiredTimer against newer parked program = true, want false")
	}
	select {
	case <-call.interrupted:
		t.Fatal("stale timer with failed lease lookup interrupted a newer parked program")
	default:
	}
	status, _ = f.lease(t, parkedLeaseID)
	if status != "armed" {
		t.Fatalf("newer parked program lease status = %q, want armed", status)
	}

	call.parked.Settle(ctx, "done", nil)

	// 4. An active wait with the same deadline as the timer is settled and wakes.
	matchingLease, err := f.store.Arm(ctx, awaitstore.Lease{
		SessionID: parkSession, ProjectID: testdbseed.DefaultProjectID,
		ToolCallID: "call-matching-wait", Reason: "matching wait",
		Deadline: timerDeadline,
	})
	testutil.FailErr(t, "arm matching lease", err)

	shouldWake, err = f.loop.Waits.settleExpiredTimer(ctx, parkSession, "", true, timerDeadline)
	testutil.FailErr(t, "settleExpiredTimer against matching wait", err)
	if !shouldWake {
		t.Fatal("settleExpiredTimer against matching wait = false, want true")
	}
	status, winner := f.lease(t, matchingLease.ID)
	if status != "timed_out" {
		t.Fatalf("matching lease status = %q, want timed_out", status)
	}
	if winner.Outcome != awaitstore.OutcomeTimedOut {
		t.Fatalf("matching lease winner = %+v, want timed_out", winner)
	}
}

func TestPromoteSettleFailureRetriesViaDeferSettleRetry(t *testing.T) {
	f := newParkFixture(t)
	synctest.Test(t, func(t *testing.T) {
		defer f.loop.ForgetSession(context.Background(), parkSession)
		ctx := t.Context()
		var resumes atomic.Int32
		deps := loopDepsForTest()
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: parkSession, Status: api.SessionStatusIdle}, nil
		}
		deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason { return "" }
		deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
			if err := delivery.Admitted(); err != nil {
				return nil, err
			}
			resumes.Add(1)
			return &promptresult.Result{}, nil
		}
		f.loop.SetDeps(deps)

		call := f.park(t, "program-promote-retry", "partial")
		leaseID := call.parked.LeaseID()

		_, err := f.database.ExecContext(ctx, `
			CREATE TRIGGER fail_promote_settle
			BEFORE UPDATE ON wait_leases
			BEGIN
				SELECT RAISE(ABORT, 'injected promote settle failure');
			END;
		`)
		testutil.FailErr(t, "create fail trigger", err)

		err = call.parked.Promote(ctx, func() (tools.PromotedProgram, error) {
			return tools.PromotedProgram{Result: "promoted-output", Handle: "cmd-1"}, nil
		})
		testutil.FailErr(t, "Promote", err)
		synctest.Wait()

		status, _ := f.lease(t, leaseID)
		if status != "armed" {
			t.Fatalf("lease status while SettleLease failing = %q, want armed", status)
		}
		if resumes.Load() != 0 {
			t.Fatalf("resumes while SettleLease failing = %d, want 0", resumes.Load())
		}

		_, err = f.database.ExecContext(ctx, `DROP TRIGGER fail_promote_settle`)
		testutil.FailErr(t, "drop fail trigger", err)

		time.Sleep(defaultReadRetryBaseDelay * 2)
		synctest.Wait()

		status, winner := f.lease(t, leaseID)
		if status != "resolved" {
			t.Fatalf("lease status after retry = %q, want resolved", status)
		}
		if winner.Outcome != awaitstore.OutcomeRefused || winner.Handle != "cmd-1" || winner.Report != "promoted-output" {
			t.Fatalf("winner = %+v, want refused handle=cmd-1 report=promoted-output", winner)
		}
		if resumes.Load() != 1 {
			t.Fatalf("resumes after retry = %d, want 1", resumes.Load())
		}
	})
}

func TestTimerDuringPromoteDefersWakeUntilPromoteFinishes(t *testing.T) {
	f := newParkFixture(t)
	synctest.Test(t, func(t *testing.T) {
		defer f.loop.ForgetSession(context.Background(), parkSession)
		ctx := t.Context()
		deps := loopDepsForTest()
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: parkSession, Status: api.SessionStatusIdle}, nil
		}
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason { return "" }
		var prompts atomic.Int32
		var received []awaitstore.Condition
		deps.RunPrompt = func(runCtx context.Context, _ HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			received = append(received, f.loop.Deliveries.TakeEndedWaits(runCtx, parkSession)...)
			return &promptresult.Result{}, nil
		}
		f.loop.SetDeps(deps)

		call := f.park(t, "program-timer-during-promote", "partial-result")
		leaseID := call.parked.LeaseID()
		f.loop.Waits.EnterSleep(ctx, parkSession, time.Now().UTC().Add(50*time.Millisecond), "deadline wait", []WaitTrigger{WaitTriggerTimer}, nil, SleepMoverHost, SleepHoldExplicitWait)

		promoteStarted := make(chan struct{})
		releasePromote := make(chan struct{})
		promoteDone := make(chan error, 1)
		go func() {
			promoteDone <- call.parked.Promote(ctx, func() (tools.PromotedProgram, error) {
				close(promoteStarted)
				<-releasePromote
				return tools.PromotedProgram{Result: "promoted", Handle: "cmd-1"}, nil
			})
		}()
		<-promoteStarted

		// Timer fires while Promote is in flight; it must be noted without waking prematurely.
		time.Sleep(60 * time.Millisecond)
		synctest.Wait()

		if prompts.Load() != 0 {
			t.Fatalf("prompts while Promote still running = %d, want 0", prompts.Load())
		}
		status, _ := f.lease(t, leaseID)
		if status != "armed" {
			t.Fatalf("lease status while Promote still running = %q, want armed", status)
		}

		close(releasePromote)
		testutil.FailErr(t, "Promote", <-promoteDone)
		synctest.Wait()

		if prompts.Load() != 1 {
			t.Fatalf("prompts after Promote settled deferred timer = %d, want 1", prompts.Load())
		}
		if len(received) != 1 || received[0].Outcome != awaitstore.OutcomeInterrupted || received[0].Report != "partial-result" {
			t.Fatalf("received ended waits = %+v, want 1 interrupted wait with partial-result", received)
		}
		status, winner := f.lease(t, leaseID)
		if status != "interrupted" || winner.Report != "partial-result" {
			t.Fatalf("settled lease = (%q, %+v), want interrupted with partial-result", status, winner)
		}
	})
}

func TestInterruptSleepSettleFailureRetriesAfterClearPending(t *testing.T) {
	f := newParkFixture(t)
	synctest.Test(t, func(t *testing.T) {
		defer f.loop.ForgetSession(context.Background(), parkSession)
		ctx := t.Context()
		deps := loopDepsForTest()
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: parkSession, Status: api.SessionStatusIdle}, nil
		}
		deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason { return "" }
		var prompts atomic.Int32
		deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			return &promptresult.Result{}, nil
		}
		f.loop.SetDeps(deps)

		call := f.park(t, "program-interrupt-sleep-retry", "partial-result")
		leaseID := call.parked.LeaseID()

		_, err := f.database.ExecContext(ctx, `
			CREATE TRIGGER fail_interrupt_sleep_settle
			BEFORE UPDATE ON wait_leases
			BEGIN
				SELECT RAISE(ABORT, 'injected interruptSleep settle failure');
			END;
		`)
		testutil.FailErr(t, "create fail trigger", err)

		f.loop.Waits.InterruptSleep(ctx, parkSession)
		select {
		case <-call.interrupted:
		default:
			t.Fatal("expected InterruptSleep to interrupt parked program")
		}
		status, _ := f.lease(t, leaseID)
		if status != "armed" {
			t.Fatalf("lease status while SettleLease failing = %q, want armed", status)
		}

		_, err = f.database.ExecContext(ctx, `DROP TRIGGER fail_interrupt_sleep_settle`)
		testutil.FailErr(t, "drop fail trigger", err)

		time.Sleep(defaultReadRetryBaseDelay * 2)
		synctest.Wait()

		status, winner := f.lease(t, leaseID)
		if status != "interrupted" || winner.Outcome != awaitstore.OutcomeInterrupted || winner.Report != "partial-result" {
			t.Fatalf("lease after retry = (%q, %+v), want interrupted with partial-result", status, winner)
		}
		ended := f.loop.Deliveries.TakeEndedWaits(ctx, parkSession)
		if len(ended) != 1 || ended[0].Outcome != awaitstore.OutcomeInterrupted || ended[0].Report != "partial-result" {
			t.Fatalf("ended waits after retry = %+v, want 1 interrupted wait with partial-result", ended)
		}
		if prompts.Load() != 0 {
			t.Fatalf("prompts after user interrupt retry = %d, want 0", prompts.Load())
		}
	})
}

func TestFailedLeaseLookupTimerSkipsAlreadySettledWaitBeforeRetry(t *testing.T) {
	f := newParkFixture(t)
	synctest.Test(t, func(t *testing.T) {
		defer f.loop.ForgetSession(context.Background(), parkSession)
		ctx := t.Context()
		deadline := time.Now().UTC().Add(50 * time.Millisecond)

		lease, err := f.store.Arm(ctx, awaitstore.Lease{
			SessionID: parkSession, ProjectID: testdbseed.DefaultProjectID,
			ToolCallID: "call-settled-before-retry", Reason: "wait",
			Deadline: deadline,
		})
		testutil.FailErr(t, "arm wait lease", err)
		won, err := f.store.SettleLease(ctx, lease.ID, "resolved", awaitstore.Condition{Kind: "worker", Outcome: awaitstore.OutcomeSatisfied})
		testutil.FailErr(t, "settle wait lease", err)
		if !won {
			t.Fatal("SettleLease did not win")
		}

		// With leaseLookupFailed and no open wait, a settled wait with the same deadline must not wake again.
		shouldWake, err := f.loop.Waits.settleExpiredTimer(ctx, parkSession, "", true, deadline)
		testutil.FailErr(t, "settleExpiredTimer against settled wait", err)
		if shouldWake {
			t.Fatal("settleExpiredTimer woke even though a settled wait of this chat has the same deadline")
		}

		// A deadline with no settled wait still wakes.
		shouldWake, err = f.loop.Waits.settleExpiredTimer(ctx, parkSession, "", true, deadline.Add(time.Minute))
		testutil.FailErr(t, "settleExpiredTimer with unmatched deadline", err)
		if !shouldWake {
			t.Fatal("settleExpiredTimer did not wake when no settled wait has this deadline")
		}
	})
}

func TestSettleDurableWaitWakeDeferredDuringLongPromotePreservesOriginalWake(t *testing.T) {
	f := newParkFixture(t)
	synctest.Test(t, func(t *testing.T) {
		defer f.loop.ForgetSession(context.Background(), parkSession)
		ctx := t.Context()
		deps := loopDepsForTest()
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: parkSession, Status: api.SessionStatusIdle}, nil
		}
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason { return "" }
		var exhausted atomic.Int32
		deps.OnReadRecoveryExhausted = func(context.Context, string, error) {
			exhausted.Add(1)
		}
		var receivedWakes []HostWakeActionableInput
		deps.RunPrompt = func(_ context.Context, in HostWakeActionableInput) (*promptresult.Result, error) {
			receivedWakes = append(receivedWakes, in)
			return &promptresult.Result{}, nil
		}
		f.loop.SetDeps(deps)

		call := f.park(t, "program-long-promote", "partial-result")
		promoteStarted := make(chan struct{})
		releasePromote := make(chan struct{})
		promoteDone := make(chan error, 1)
		go func() {
			promoteDone <- call.parked.Promote(ctx, func() (tools.PromotedProgram, error) {
				close(promoteStarted)
				<-releasePromote
				return tools.PromotedProgram{Result: "promoted", Handle: "cmd-1"}, nil
			})
		}()
		<-promoteStarted

		// A blocked gate may end a parked wait. It arrives while Promote is in flight.
		origEnv := anchor.Envelope{Subject: "gate-42", Vars: map[string]any{"gate": "gate-42"}}
		f.loop.Nudges.deliverNudge(ctx, parkSession, pendingLoopWake{
			wake:   anchor.GateBlocked,
			inform: anchor.GateBlocked,
			env:    origEnv,
		})

		// Advance fake time well past 5 retry attempts while Promote is still running.
		for range 8 {
			time.Sleep(defaultReadRetryBaseDelay * 2)
			synctest.Wait()
		}
		if exhausted.Load() != 0 {
			t.Fatalf("long Promote exhausted retry attempts: %d", exhausted.Load())
		}
		if len(receivedWakes) != 0 {
			t.Fatalf("wakes delivered before Promote finished: %+v", receivedWakes)
		}

		// Finish Promote; the original wake must be delivered intact (not a bare WaitTimerFired).
		close(releasePromote)
		testutil.FailErr(t, "Promote", <-promoteDone)
		synctest.Wait()
		time.Sleep(defaultReadRetryBaseDelay * 2)
		synctest.Wait()

		if len(receivedWakes) != 1 {
			t.Fatalf("received wakes = %d, want 1 (%+v)", len(receivedWakes), receivedWakes)
		}
		got := receivedWakes[0]
		if got.Wake != anchor.GateBlocked || got.Inform != anchor.GateBlocked || got.Env.Subject != "gate-42" {
			t.Fatalf("delivered wake = %+v, want original GateBlocked with Subject=gate-42", got)
		}
	})
}

func TestStopSleepRetriesParkedSettleWhileExplicitlyStoppedWithoutStartingTurn(t *testing.T) {
	f := newParkFixture(t)
	synctest.Test(t, func(t *testing.T) {
		defer f.loop.ForgetSession(context.Background(), parkSession)
		ctx := t.Context()
		deps := loopDepsForTest()
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: parkSession, Status: api.SessionStatusIdle}, nil
		}
		deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason { return "" }
		var prompts atomic.Int32
		deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			return &promptresult.Result{}, nil
		}
		f.loop.SetDeps(deps)

		call := f.park(t, "program-stop-sleep-retry", "partial-stop")
		leaseID := call.parked.LeaseID()

		_, err := f.database.ExecContext(ctx, `
			CREATE TRIGGER fail_stop_sleep_settle
			BEFORE UPDATE ON wait_leases
			BEGIN
				SELECT RAISE(ABORT, 'injected stopSleep settle failure');
			END;
		`)
		testutil.FailErr(t, "create fail trigger", err)

		f.loop.Waits.StopSleep(ctx, parkSession)
		if !f.loop.Waits.isExplicitlyStopped(parkSession) {
			t.Fatal("expected session to be marked explicitly stopped")
		}
		status, _ := f.lease(t, leaseID)
		if status != "armed" {
			t.Fatalf("lease status while SettleLease failing = %q, want armed", status)
		}

		_, err = f.database.ExecContext(ctx, `DROP TRIGGER fail_stop_sleep_settle`)
		testutil.FailErr(t, "drop fail trigger", err)

		time.Sleep(defaultReadRetryBaseDelay * 2)
		synctest.Wait()

		status, winner := f.lease(t, leaseID)
		if status != "interrupted" || winner.Outcome != awaitstore.OutcomeInterrupted || winner.Report != "partial-stop" {
			t.Fatalf("lease after StopSleep retry = (%q, %+v), want interrupted with partial-stop", status, winner)
		}
		if prompts.Load() != 0 {
			t.Fatalf("prompts started by StopSleep settle retry = %d, want 0", prompts.Load())
		}
	})
}

func TestStopSleepTimersSkipsCancelledContextRetryAndStopsPendingRetryTimers(t *testing.T) {
	t.Run("cancelled_timer_callback_does_not_schedule_retry", func(t *testing.T) {
		f := newParkFixture(t)
		synctest.Test(t, func(t *testing.T) {
			// The sleep timer belongs to this bubble, so its session ends here too.
			defer f.loop.ForgetSession(context.Background(), parkSession)
			ctx := t.Context()
			lease, err := f.store.Arm(ctx, awaitstore.Lease{
				SessionID: parkSession, ProjectID: testdbseed.DefaultProjectID,
				ToolCallID: "call-shutdown-open", Reason: "wait across restart",
				Deadline: time.Now().UTC().Add(50 * time.Millisecond),
			})
			testutil.FailErr(t, "arm lease", err)

			// Inject a trigger that fails SettleLease, then arm the timer and stop timers.
			_, err = f.database.ExecContext(ctx, `
				CREATE TRIGGER fail_shutdown_timer_settle
				BEFORE UPDATE ON wait_leases
				BEGIN
					SELECT RAISE(ABORT, 'injected timer settle failure');
				END;
			`)
			testutil.FailErr(t, "create fail trigger", err)

			f.loop.Waits.enterSleep(ctx, parkSession, sleepArm{
				until:    lease.Deadline,
				reason:   "wait across restart",
				triggers: []WaitTrigger{WaitTriggerTimer},
				mover:    SleepMoverHost,
				holdKind: SleepHoldExplicitWait,
				leaseID:  lease.ID,
			})

			// Fire the timer so it schedules a retry timer, then close the app via StopSleepTimers.
			time.Sleep(60 * time.Millisecond)
			synctest.Wait()

			f.loop.Waits.StopSleepTimers()

			// Even after the DB recovers and fake time advances, the stopped retry timer must not fire.
			_, err = f.database.ExecContext(ctx, `DROP TRIGGER fail_shutdown_timer_settle`)
			testutil.FailErr(t, "drop fail trigger", err)

			time.Sleep(maxReadRetryDelay * 2)
			synctest.Wait()

			status, _ := f.lease(t, lease.ID)
			if status != "armed" {
				t.Fatalf("lease status after StopSleepTimers = %q, want armed (left open for next start)", status)
			}
		})
	})

	t.Run("cancelled_context_error_returns_without_retry", func(t *testing.T) {
		f := newParkFixture(t)
		synctest.Test(t, func(t *testing.T) {
			// The sleep timer belongs to this bubble, so its session ends here too.
			defer f.loop.ForgetSession(context.Background(), parkSession)
			ctx := t.Context()
			lease, err := f.store.Arm(ctx, awaitstore.Lease{
				SessionID: parkSession, ProjectID: testdbseed.DefaultProjectID,
				ToolCallID: "call-cancel-ctx", Reason: "wait",
				Deadline: time.Now().UTC().Add(50 * time.Millisecond),
			})
			testutil.FailErr(t, "arm lease", err)

			cancelCtx, cancel := context.WithCancel(ctx)
			cancel()
			_, settleErr := f.loop.Waits.settleExpiredTimer(cancelCtx, parkSession, lease.ID, false, lease.Deadline)
			if settleErr == nil {
				t.Fatal("expected error from canceled context in settleExpiredTimer")
			}

			// Verify StopSleepTimers prevents any retry from firing even if deferred.
			f.loop.Waits.StopSleepTimers()
			time.Sleep(maxReadRetryDelay * 2)
			synctest.Wait()

			status, _ := f.lease(t, lease.ID)
			if status != "armed" {
				t.Fatalf("lease status after canceled shutdown = %q, want armed", status)
			}
		})
	})
}

func TestReleaseSessionDropsFailedParkedProgramAndRetiresLeaseWithoutRetry(t *testing.T) {
	f := newParkFixture(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		call := f.park(t, "program-release-fail", "partial-release")
		leaseID := call.parked.LeaseID()

		// Fail only SettleLease (which updates status = 'interrupted'), while allowing
		// RetireSession (which updates status = 'canceled') to succeed.
		_, err := f.database.ExecContext(ctx, `
			CREATE TRIGGER fail_release_interrupt_only
			BEFORE UPDATE ON wait_leases
			WHEN NEW.status = 'interrupted'
			BEGIN
				SELECT RAISE(ABORT, 'injected interruptParkedProgram failure');
			END;
		`)
		testutil.FailErr(t, "create selective fail trigger", err)

		f.loop.ForgetSession(ctx, parkSession)
		synctest.Wait()

		if _, stillParked := f.loop.Subscriptions.parkedPrograms.Load(parkSession); stillParked {
			t.Fatal("parkedPrograms retained entry after failed interruptParkedProgram in releaseSession")
		}
		status, _ := f.lease(t, leaseID)
		if status != "canceled" {
			t.Fatalf("lease status after releaseSession = %q, want canceled via interruptUnownedLeases", status)
		}

		// Ensure no retry timer fires for the closed chat.
		time.Sleep(maxReadRetryDelay * 2)
		synctest.Wait()
		if f.loop.Nudges.HasPendingLoopWakes(parkSession) {
			t.Fatal("closed chat retained pending retry wakes")
		}
	})
}
