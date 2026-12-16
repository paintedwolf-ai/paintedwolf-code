package loopwake

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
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
		f.loop.Observations.ObservePrompt(ctx, sessionID)(inject.CoordinatorTurnFrame{
			ObservedWorkerJobIDs: []string{"job-a", "job-b"},
		})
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
		[]WaitTrigger{WaitTriggerTimer, WaitTriggerAllWorkersIdle}, nil, SleepMoverHost, SleepHoldExplicitWait,
	)
	f.loop.Waits.MarkWaitCalled("session")
	if f.loop.Waits.OnTurnComplete(t.Context(), "session", UserTurnFacts()) != UserTurnContinues {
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

// TestWaitResumePostAckPreservesActionableDeferredWake verifies that deferring
// a concurrent nudge while RunWaitResume holds promptActive still drains and
// delivers the nudge after RunWaitResume exits when the intent remains actionable.
func TestWaitResumePostAckPreservesActionableDeferredWake(t *testing.T) {
	f := newQueuedWaitFixture(t)
	var resumes atomic.Int32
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
		[]WaitTrigger{WaitTriggerTimer, WaitTriggerAllWorkersIdle}, nil, SleepMoverHost, SleepHoldExplicitWait,
	)
	f.loop.Waits.MarkWaitCalled("session")
	if f.loop.Waits.OnTurnComplete(t.Context(), "session", UserTurnFacts()) != UserTurnContinues {
		t.Fatal("wait settled the visible turn")
	}

	f.loop.Nudges.NudgeAfterWorkerJobTerminal(
		t.Context(), "session", "job-a",
		anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{},
	)
	select {
	case <-admittedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for RunWaitResume to call delivery.Admitted()")
	}

	f.loop.Nudges.NudgeAfterWorkerJobTerminal(
		t.Context(), "session", "job-b",
		anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{},
	)
	f.loop.Nudges.DrainPending(t.Context(), "session")
	if f.prompts.Load() != 0 {
		t.Fatalf("expected concurrent wake to defer while RunWaitResume is active, got prompts=%d", f.prompts.Load())
	}

	close(releaseResumeCh)
	f.loop.Turns.WaitForAsyncTurns(t.Context())
	f.loop.Nudges.DrainPending(t.Context(), "session")
	f.loop.Turns.WaitForAsyncTurns(t.Context())

	if resumes.Load() != 1 || f.prompts.Load() != 1 {
		t.Fatalf("expected deferred actionable wake to drain after RunWaitResume exit: resumes=%d prompts=%d (want 1, 1)",
			resumes.Load(), f.prompts.Load())
	}
}

// TestWaitResumeFailurePreservesRetryBackoff verifies that a failed/unacknowledged
// RunWaitResume releases promptActive without bypassing scheduleWaitResumeRetry's
// backoff — even when a concurrent nudge invokes resumePendingWait during backoff —
// and that the scheduled retry itself then succeeds and clears the durable winner.
func TestWaitResumeFailurePreservesRetryBackoff(t *testing.T) {
	f := newQueuedWaitFixture(t)
	var attempts atomic.Int32
	var retryScheduledDuringSecond atomic.Bool
	var winnerRef atomic.Pointer[waitWinner]
	retrySucceeded := make(chan struct{})
	f.deps.WorkerCycleIdle = func(context.Context, *api.Session, string) (bool, error) {
		return true, nil
	}
	f.deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		if attempts.Add(1) == 1 {
			return nil, errors.New("transient admission failure")
		}
		if w := winnerRef.Load(); w != nil {
			retryScheduledDuringSecond.Store(w.retryScheduled.Load())
		}
		if err := delivery.Admitted(); err != nil {
			return nil, err
		}
		close(retrySucceeded)
		return &promptresult.Result{}, nil
	}
	f.loop.SetDeps(f.deps)

	deadline := time.Now().Add(time.Hour)
	cond := awaitstore.Condition{Kind: string(WaitTriggerAllWorkersIdle), Outcome: "satisfied"}
	lease, err := f.store.Arm(t.Context(), awaitstore.Lease{
		SessionID:  "session",
		ProjectID:  testdbseed.DefaultProjectID,
		ToolCallID: "wait-retry",
		ProfileID:  "implement",
		Deadline:   deadline,
		Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerAllWorkersIdle)}},
	})
	testutil.FailErr(t, "arm retry wait", err)
	settled, err := f.store.SettleLease(t.Context(), lease.ID, "resolved", cond)
	testutil.FailErr(t, "settle retry wait lease", err)
	if !settled {
		t.Fatal("expected SettleLease to mark armed lease resolved")
	}
	f.lease = lease

	winner := f.loop.Deliveries.rememberWaitDelivery(
		t.Context(), "session", testdbseed.DefaultProjectID, lease.ID, cond, WaitLease{},
	)
	winnerRef.Store(winner)
	f.loop.Deliveries.runWaitResume(t.Context(), "session", winner)
	if f.loop.Turns.Active("session") {
		t.Fatal("expected promptActive to be released after failed RunWaitResume")
	}
	if !winner.retryScheduled.Load() {
		t.Fatal("expected retryScheduled to be armed after failed RunWaitResume")
	}
	// A fresh nudge during backoff calls resumePendingWait -> runWaitResumeAsync;
	// it must NOT bypass the armed retry timer.
	f.loop.Nudges.NudgeAfterWorkerJobTerminal(
		t.Context(), "session", "job-during-backoff",
		anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{},
	)
	if got := attempts.Load(); got != 1 {
		t.Fatalf("concurrent nudge bypassed retry backoff: attempts=%d (want 1 while retryScheduled)", got)
	}
	// Wait for the scheduled retry timer itself to fire, succeed, and clear the winner.
	select {
	case <-retrySucceeded:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for scheduled retry to succeed")
	}
	f.loop.Turns.WaitForAsyncTurns(t.Context())
	if retryScheduledDuringSecond.Load() {
		t.Fatal("expected retryScheduled to be cleared before second RunWaitResume invocation")
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("expected exactly 2 bounded attempts (initial + scheduled retry), got %d", got)
	}
	if f.loop.Deliveries.sameWaitWinner("session", winner) {
		t.Fatal("expected winner to clear after scheduled retry admission")
	}
	if f.loop.Turns.Active("session") {
		t.Fatal("expected promptActive to be released after scheduled retry")
	}
	var status string
	var deliveredAt sql.NullString
	testutil.FailErr(t, "read durable retry lease",
		f.store.DB.QueryRowContext(t.Context(), "SELECT status, resume_delivered_at FROM wait_leases WHERE id = ?", lease.ID).Scan(&status, &deliveredAt))
	if status != "resolved" || !deliveredAt.Valid || deliveredAt.String == "" {
		t.Fatalf("expected durable lease resolved with resume_delivered_at set, got status=%q delivered=%+v", status, deliveredAt)
	}
}

// TestWaitResumeStaleWinnerReleasesOwnershipAndRedrains verifies that when a
// winner is superseded while RunWaitResume holds promptActive and legitimate
// pending work is already queued, runWaitResume releases ownership cleanly and
// redrains that already-queued pending notice.
func TestWaitResumeStaleWinnerReleasesOwnershipAndRedrains(t *testing.T) {
	f := newQueuedWaitFixture(t)
	enteredResume := make(chan struct{})
	releaseResume := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseResume:
		default:
			close(releaseResume)
		}
	})
	f.deps.WorkerCycleIdle = func(context.Context, *api.Session, string) (bool, error) {
		return true, nil
	}
	f.deps.RunWaitResume = func(ctx context.Context, _ string, _ WaitDelivery) (*promptresult.Result, error) {
		close(enteredResume)
		select {
		case <-releaseResume:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		// Return without calling Admitted(); winner was superseded while held.
		return nil, nil
	}
	f.loop.SetDeps(f.deps)

	stale := f.loop.Deliveries.rememberWaitDelivery(
		t.Context(), "session", testdbseed.DefaultProjectID, "lease-stale",
		awaitstore.Condition{Kind: string(WaitTriggerAllWorkersIdle), Outcome: "satisfied"},
		WaitLease{},
	)
	f.loop.Deliveries.runWaitResumeAsync(t.Context(), "session")
	select {
	case <-enteredResume:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for RunWaitResume to hold ownership")
	}
	// Supersede/cancel the winner while promptActive is held, then queue a
	// legitimate pending notice before releasing RunWaitResume.
	if !f.loop.Deliveries.waitWinners.CompareAndDelete("session", stale) {
		t.Fatal("expected stale winner to be present while held")
	}
	f.loop.Nudges.NudgeAfterWorkerJobTerminal(
		t.Context(), "session", "job-queued-while-held",
		anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{},
	)
	if f.prompts.Load() != 0 {
		t.Fatalf("expected queued notice to wait while superseded RunWaitResume holds ownership, got prompts=%d", f.prompts.Load())
	}
	close(releaseResume)
	f.loop.Turns.WaitForAsyncTurns(t.Context())
	if f.loop.Turns.Active("session") {
		t.Fatal("expected promptActive to be released after superseded RunWaitResume")
	}
	if f.prompts.Load() != 1 {
		t.Fatalf("expected already-queued pending notice to redrain automatically after superseded RunWaitResume exit, got prompts=%d", f.prompts.Load())
	}
}
