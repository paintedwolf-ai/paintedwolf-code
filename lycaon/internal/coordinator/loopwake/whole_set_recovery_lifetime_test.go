package loopwake

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRecoveredWholeSetRecheckCancelDuringBlockedReadNeverSettlesOrDispatches(t *testing.T) {
	h := newWholeSetHarness(t, "parent-rec-cancel")
	h.loop.Subscriptions.recoveredRecheckBaseDelay = 5 * time.Millisecond
	gen := h.bumpGen()
	unk := &workeroutcomes.ReadUnknownError{Kind: workeroutcomes.ReadUnknownReadFailed, SessionID: h.sessionID, Detail: "transient"}
	h.setReading(workeroutcomes.ParentReading{Known: false, Unknown: unk}, unk)

	entered := make(chan struct{})
	release := make(chan struct{})
	h.mu.Lock()
	h.readCount = 0
	h.onRead = func(attempt int) {
		if attempt == 2 {
			close(entered)
			<-release
			h.setReading(workeroutcomes.ParentReading{
				ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
				Workers: []workeroutcomes.WorkerReading{idleWorkerReading(h.sessionID, "rev-1", "job-1", "complete")},
			}, nil)
		}
	}
	h.mu.Unlock()

	lease, err := h.awaitDB.Arm(t.Context(), awaitstore.Lease{
		SessionID: h.sessionID, ProjectID: h.projectID, ProfileID: "coordinator",
		Deadline:   time.Now().UTC().Add(10 * time.Minute),
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		Reason:     "wait",
	})
	testutil.FailErr(t, "Arm", err)

	testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(t.Context(), h.loop.Subscriptions, h.awaitDB))
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for recheck read to start")
	}

	// Shut down engine timers/work while read is blocked, then release read.
	h.loop.Waits.StopSleepTimers()
	close(release)
	testutil.FailErr(t, "WaitSleepTimers", h.loop.Waits.WaitSleepTimers(t.Context()))

	// Lease must remain armed; neither settlement nor failure dispatch may occur.
	active, ok, err := h.awaitDB.ForSession(t.Context(), h.sessionID)
	testutil.FailErr(t, "ForSession", err)
	if !ok || active.ID != lease.ID {
		t.Fatalf("lease must stay armed after shutdown during blocked read; active=%v id=%q", ok, active.ID)
	}
	h.mu.Lock()
	gotResumes := len(h.resumes)
	h.mu.Unlock()
	if gotResumes != 0 || len(h.failureCh) != 0 {
		t.Fatalf("resumes=%d failures=%d, want 0 after shutdown", gotResumes, len(h.failureCh))
	}
}

func TestRecoveredWholeSetRecheckDeadlineCrossedDuringBlockedReadNeverSatisfies(t *testing.T) {
	h := newWholeSetHarness(t, "parent-rec-deadline")
	clock := newWW03ManualClock(time.Now().UTC())
	h.loop.Subscriptions.SetClock(clock)
	h.loop.Subscriptions.recoveredRecheckBaseDelay = 10 * time.Millisecond
	gen := h.bumpGen()
	unk := &workeroutcomes.ReadUnknownError{Kind: workeroutcomes.ReadUnknownReadFailed, SessionID: h.sessionID, Detail: "transient"}
	h.setReading(workeroutcomes.ParentReading{Known: false, Unknown: unk}, unk)

	deadline := clock.Now().Add(10 * time.Second)
	attempt2Entered := make(chan struct{})
	releaseAttempt2 := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseAttempt2) }) }
	t.Cleanup(release)
	var enteredBeforeExpiry atomic.Bool
	var completedAfterExpiry atomic.Bool
	h.mu.Lock()
	h.readCount = 0
	h.onRead = func(attempt int) {
		if attempt == 2 {
			enteredBeforeExpiry.Store(clock.Now().Before(deadline))
			close(attempt2Entered)
			select {
			case <-releaseAttempt2:
			case <-t.Context().Done():
				return
			}
			completedAfterExpiry.Store(!clock.Now().Before(deadline))
			h.setReading(workeroutcomes.ParentReading{
				ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
				Workers: []workeroutcomes.WorkerReading{idleWorkerReading(h.sessionID, "rev-1", "job-1", "complete")},
			}, nil)
		}
	}
	h.mu.Unlock()

	lease, err := h.awaitDB.Arm(t.Context(), awaitstore.Lease{
		SessionID: h.sessionID, ProjectID: h.projectID, ProfileID: "coordinator",
		Deadline:   deadline,
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		Reason:     "wait",
	})
	testutil.FailErr(t, "Arm", err)

	testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(t.Context(), h.loop.Subscriptions, h.awaitDB))
	testutil.WaitFor(t, "recovered recheck timer armed", func() bool {
		return clock.Pending() > 0
	})
	clock.Advance(10 * time.Millisecond)
	testutil.AwaitClosed(t, "attempt 2 enters before expiry", attempt2Entered)
	if !enteredBeforeExpiry.Load() {
		t.Fatal("attempt 2 must enter before lease deadline")
	}
	clock.Advance(15 * time.Second)
	release()
	// Recheck observes expiry and exits cleanly without shutdown cancellation; bound the join so a regression fails fast.
	joinCtx, cancelJoin := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelJoin()
	testutil.FailErr(t, "WaitSleepTimers", h.loop.Waits.WaitSleepTimers(joinCtx))
	if !completedAfterExpiry.Load() {
		t.Fatal("attempt 2 must complete after lease deadline")
	}

	// Verify no all_workers_idle satisfied winner was committed.
	resumes, err := h.awaitDB.PendingAgentResumes(t.Context())
	testutil.FailErr(t, "PendingAgentResumes", err)
	for _, r := range resumes {
		if r.ID == lease.ID && r.Winner.Kind == "all_workers_idle" && r.Winner.Outcome == "satisfied" {
			t.Fatalf("expired lease must never settle as all_workers_idle satisfied: %+v", r.Winner)
		}
	}
	h.mu.Lock()
	for _, d := range h.resumes {
		if d.LeaseID == lease.ID && d.Condition.Kind == "all_workers_idle" && d.Condition.Outcome == "satisfied" {
			t.Fatalf("expired lease must never deliver all_workers_idle satisfied: %+v", d.Condition)
		}
	}
	h.mu.Unlock()
}

func TestRecoveredWholeSetRecheckOtherWinnerPreserved(t *testing.T) {
	h := newWholeSetHarness(t, "parent-rec-otherwin")
	clock := newWW03ManualClock(time.Now().UTC())
	h.loop.Subscriptions.SetClock(clock)
	h.loop.Subscriptions.recoveredRecheckBaseDelay = 25 * time.Millisecond
	unk := &workeroutcomes.ReadUnknownError{Kind: workeroutcomes.ReadUnknownReadFailed, SessionID: h.sessionID, Detail: "transient"}
	h.setReading(workeroutcomes.ParentReading{Known: false, Unknown: unk}, unk)

	lease, err := h.awaitDB.Arm(t.Context(), awaitstore.Lease{
		SessionID: h.sessionID, ProjectID: h.projectID, ProfileID: "coordinator",
		Deadline: clock.Now().Add(10 * time.Minute),
		Conditions: []awaitstore.Condition{
			{Kind: string(WaitTriggerAllWorkersIdle)},
			{Kind: string(WaitTriggerNextWorkerDone), Handles: []string{"job-1"}},
		},
		Reason: "wait",
	})
	testutil.FailErr(t, "Arm", err)

	testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(t.Context(), h.loop.Subscriptions, h.awaitDB))
	testutil.WaitFor(t, "recovered recheck timer armed", func() bool {
		return clock.Pending() == 1
	})

	// Another winning condition on this lease settles it before the recheck fires.
	won, err := h.awaitDB.SettleLease(t.Context(), lease.ID, "resolved", awaitstore.Condition{
		Kind: string(WaitTriggerNextWorkerDone), Outcome: "satisfied", Handles: []string{"job-1"},
	})
	testutil.FailErr(t, "SettleLease next_worker_done", err)
	if !won {
		t.Fatal("expected next_worker_done to settle lease")
	}

	// Advance clock so recheck wakes, observes settled lease, and exits without shutdown cancellation; bound the join so a regression fails fast.
	clock.Advance(25 * time.Millisecond)
	joinCtx, cancelJoin := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelJoin()
	testutil.FailErr(t, "WaitSleepTimers", h.loop.Waits.WaitSleepTimers(joinCtx))
	if pending := clock.Pending(); pending != 0 {
		t.Fatalf("pending recheck timers = %d, want 0 after observing settled lease", pending)
	}
	h.mu.Lock()
	reads := h.readCount
	h.mu.Unlock()
	if reads != 1 {
		t.Fatalf("worker reads = %d, want 1 (recheck should exit on observing settled lease)", reads)
	}

	resumes, err := h.awaitDB.PendingAgentResumes(t.Context())
	testutil.FailErr(t, "PendingAgentResumes", err)
	if len(resumes) != 1 || resumes[0].ID != lease.ID || resumes[0].Winner.Kind != string(WaitTriggerNextWorkerDone) {
		t.Fatalf("expected preserved %s winner for lease %s, got %+v", WaitTriggerNextWorkerDone, lease.ID, resumes)
	}
	if len(h.failureCh) != 0 {
		t.Fatalf("unexpected host failure when another winner settled the lease")
	}
}

func TestRecoveredWholeSetRecheckUnreadableStoreSurfacesHostFailureWithoutModel(t *testing.T) {
	h := newWholeSetHarness(t, "parent-rec-closeddb")
	h.loop.Subscriptions.recoveredRecheckBaseDelay = 5 * time.Millisecond
	unk := &workeroutcomes.ReadUnknownError{Kind: workeroutcomes.ReadUnknownReadFailed, SessionID: h.sessionID, Detail: "transient"}
	h.setReading(workeroutcomes.ParentReading{Known: false, Unknown: unk}, unk)

	lease, err := h.awaitDB.Arm(t.Context(), awaitstore.Lease{
		SessionID: h.sessionID, ProjectID: h.projectID, ProfileID: "coordinator",
		Deadline:   time.Now().UTC().Add(10 * time.Minute),
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		Reason:     "wait",
	})
	testutil.FailErr(t, "Arm", err)

	testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(t.Context(), h.loop.Subscriptions, h.awaitDB))
	// Make the lease store unreadable and unwritable before exhaustion.
	testutil.FailErr(t, "close db", h.db.Close())

	select {
	case failure := <-h.failureCh:
		if failure.LeaseID != lease.ID || failure.Condition.Code != workerStateUnknownCode || failure.Err == nil {
			t.Fatalf("unexpected failure for unreadable store: %+v", failure)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for host failure when lease store is unreadable")
	}
	h.mu.Lock()
	gotResumes := len(h.resumes)
	h.mu.Unlock()
	if gotResumes != 0 {
		t.Fatalf("RunWaitResume calls = %d, want 0 (never launch a model when store is unreadable)", gotResumes)
	}
}

func TestUnknownWinnerReplaySurfacesHostFailureThroughProductionDelivery(t *testing.T) {
	h := newWholeSetHarness(t, "parent-rec-replay-unk")
	lease, err := h.awaitDB.Arm(t.Context(), awaitstore.Lease{
		SessionID: h.sessionID, ProjectID: h.projectID, ProfileID: "coordinator",
		Deadline:   time.Now().UTC().Add(10 * time.Minute),
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		Reason:     "wait",
	})
	testutil.FailErr(t, "Arm", err)

	// Persist an undelivered unknown winner (simulating restart after settlement).
	won, err := h.awaitDB.SettleLease(t.Context(), lease.ID, "resolved", awaitstore.Condition{
		Kind:    string(WaitTriggerAllWorkersIdle),
		Outcome: string(workeroutcomes.WaitInterruptUnknown),
		Code:    workerStateUnknownCode,
		Report:  workerStateUnknownRecoveryReport,
	})
	testutil.FailErr(t, "SettleLease unknown", err)
	if !won {
		t.Fatal("expected unknown settle to win")
	}

	testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(context.Background(), h.loop.Subscriptions, h.awaitDB))
	select {
	case failure := <-h.failureCh:
		if failure.LeaseID != lease.ID || failure.Condition.Outcome != string(workeroutcomes.WaitInterruptUnknown) || failure.Condition.Code != workerStateUnknownCode {
			t.Fatalf("unexpected replayed unknown failure: %+v", failure)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for production delivery of replayed unknown winner")
	}
	h.loop.Turns.WaitForAsyncTurns(t.Context())
	h.mu.Lock()
	gotResumes := len(h.resumes)
	h.mu.Unlock()
	if gotResumes != 0 {
		t.Fatalf("RunWaitResume calls = %d, want 0 (unknown winner must never launch a model)", gotResumes)
	}
	pending, err := h.awaitDB.PendingAgentResumes(t.Context())
	testutil.FailErr(t, "PendingAgentResumes", err)
	if len(pending) != 0 {
		t.Fatalf("pending resumes = %d, want 0 after unknown winner delivery", len(pending))
	}
}
