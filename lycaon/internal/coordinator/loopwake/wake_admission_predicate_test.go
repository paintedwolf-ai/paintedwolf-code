package loopwake

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func waitForRetryQuiescent(t *testing.T, ctx context.Context, h *wholeSetHarness) {
	t.Helper()
	testutil.WaitFor(t, "retry callback and async turns quiescent", func() bool {
		return !h.loop.Nudges.HasPendingLoopWakes(h.sessionID) && !h.loop.Turns.Busy()
	})
	h.loop.Turns.WaitForAsyncTurns(ctx)
}

func runningWorkerReading(projectID, sessID string, decision, prereq bool) workeroutcomes.ParentReading {
	r := workeroutcomes.ParentReading{
		ProjectID:            projectID,
		CoordinatorSessionID: sessID,
		Known:                true,
		Generation:           1,
		Workers: []workeroutcomes.WorkerReading{
			{
				Key: workeroutcomes.WorkerRoundKey{
					ProjectID:            projectID,
					CoordinatorSessionID: sessID,
					WorkerID:             "w1",
					WorkerName:           "w1",
					Ordinal:              1,
					JobID:                "job-running",
				},
				State: workerstate.Working,
			},
		},
	}
	if decision {
		r.Workers = append(r.Workers, workeroutcomes.WorkerReading{
			Key: workeroutcomes.WorkerRoundKey{
				ProjectID:            projectID,
				CoordinatorSessionID: sessID,
				WorkerID:             "w2",
				WorkerName:           "w2",
				Ordinal:              1,
				JobID:                "job-decision",
			},
			State: workerstate.Asking,
		})
	}
	if prereq {
		r.Workers = append(r.Workers, workeroutcomes.WorkerReading{
			Key: workeroutcomes.WorkerRoundKey{
				ProjectID:            projectID,
				CoordinatorSessionID: sessID,
				WorkerID:             "w3",
				WorkerName:           "w3",
				Ordinal:              1,
				JobID:                "job-prereq",
			},
			State: workerstate.Waiting,
			Prerequisite: workeroutcomes.PrerequisiteState{
				Held:              true,
				HasActiveProducer: false,
				ActionableFailure: true,
			},
		})
	}
	return r
}

func TestWakeAdmissionPredicate_DeferredOrdinaryWakeAdmittedOnInterrupts(t *testing.T) {
	cases := []struct {
		name     string
		decision bool
		prereq   bool
	}{
		{name: "decision_interrupt", decision: true},
		{name: "prerequisite_interrupt", prereq: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			h := newWholeSetHarness(t, "sess-admit-"+tc.name)
			// Start with a running sibling and no interrupt so an ordinary wake defers.
			h.setReading(runningWorkerReading(h.projectID, h.sessionID, false, false), nil)

			_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
			h.loop.Turns.WaitForAsyncTurns(ctx)
			if got := h.promptCount.Load(); got != 0 {
				t.Fatalf("prompts while running sibling without interrupt = %d, want 0", got)
			}
			if !h.loop.Nudges.sessionPendingQueue(h.sessionID).hasDeferred() {
				t.Fatal("expected ordinary wake to be deferred while sibling runs without interrupt")
			}

			// Open an actionable interrupt while the sibling is still running.
			h.setReading(runningWorkerReading(h.projectID, h.sessionID, tc.decision, tc.prereq), nil)
			if h.loop.Cycles.workerCycleIdle(ctx, h.sessionID, "") {
				t.Fatal("strict workerCycleIdle must remain false while sibling is still running")
			}

			h.mu.Lock()
			readsBefore := h.readCount
			h.mu.Unlock()

			h.loop.Nudges.DrainPending(ctx, h.sessionID)
			h.loop.Turns.WaitForAsyncTurns(ctx)

			if got := h.promptCount.Load(); got != 1 {
				t.Fatalf("prompts after %s = %d, want 1", tc.name, got)
			}
			h.mu.Lock()
			readsDelta := h.readCount - readsBefore
			h.mu.Unlock()
			if readsDelta > 20 {
				t.Fatalf("excessive read count during drain (%d), indicates spin loop", readsDelta)
			}
		})
	}
}

func TestWakeAdmissionPredicate_RunnableSiblingWithoutInterruptStaysDeferred(t *testing.T) {
	ctx := t.Context()
	h := newWholeSetHarness(t, "sess-admit-ctrl-run")
	h.setReading(runningWorkerReading(h.projectID, h.sessionID, false, false), nil)

	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
	h.loop.Turns.WaitForAsyncTurns(ctx)

	h.mu.Lock()
	readsBefore := h.readCount
	h.mu.Unlock()

	h.loop.Nudges.DrainPending(ctx, h.sessionID)
	h.loop.Turns.WaitForAsyncTurns(ctx)

	if got := h.promptCount.Load(); got != 0 {
		t.Fatalf("prompts while sibling running without interrupt = %d, want 0", got)
	}
	if !h.loop.Nudges.sessionPendingQueue(h.sessionID).hasDeferred() {
		t.Fatal("expected ordinary wake to remain deferred without interrupt")
	}
	h.mu.Lock()
	readsDelta := h.readCount - readsBefore
	h.mu.Unlock()
	if readsDelta > 10 {
		t.Fatalf("excessive read count (%d) while staying deferred", readsDelta)
	}
}

func TestWakeAdmissionPredicate_IntermittentFinalRecheckFailureBoundsRecoveryWithoutSpin(t *testing.T) {
	ctx := t.Context()
	h := newWholeSetHarness(t, "sess-admit-ctrl-err")
	h.loop.Nudges.retryBaseDelay = 10 * time.Millisecond
	h.loop.Nudges.maxReadRetryAttempts = 3

	var exhausted atomic.Int32
	exhaustedCh := make(chan error, 4)
	deps := h.loop.Nudges.loopDeps()
	deps.OnReadRecoveryExhausted = func(_ context.Context, _ string, err error) {
		exhausted.Add(1)
		select {
		case exhaustedCh <- err:
		default:
		}
	}
	h.loop.Nudges.setDeps(deps)

	// Earlier reads (deliverNudge, drainPending pre-pop flush) succeed with a satisfied cycle;
	// ONLY the final prompt recheck inside runPromptSync (when Turns.Active is true) fails.
	transientErr := errors.New("intermittent final recheck sqlite busy")
	var finalRecheckFailures atomic.Int32
	h.mu.Lock()
	h.onRead = func(_ int) {
		if h.loop.Turns.Active(h.sessionID) {
			finalRecheckFailures.Add(1)
			h.setReading(workeroutcomes.ParentReading{CoordinatorSessionID: h.sessionID, Known: false}, transientErr)
		} else {
			h.setReading(workeroutcomes.ParentReading{CoordinatorSessionID: h.sessionID, Known: true, Generation: 1}, nil)
		}
	}
	h.mu.Unlock()

	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})

	select {
	case err := <-exhaustedCh:
		if !errors.Is(err, transientErr) {
			t.Fatalf("exhaustion err = %v, want %v", err, transientErr)
		}
	case <-time.After(3 * time.Second):
		h.mu.Lock()
		rc := h.readCount
		h.mu.Unlock()
		t.Fatalf("read recovery did not exhaust within 3s (reads=%d finalFailures=%d prompts=%d)", rc, finalRecheckFailures.Load(), h.promptCount.Load())
	}

	// Synchronize with retry callback completion (inFlight--) and async turns.
	waitForRetryQuiescent(t, ctx, h)
	if h.loop.Nudges.readRetryArmed(h.sessionID) {
		t.Fatal("read retry timer remained armed after exhaustion")
	}
	if h.loop.Nudges.sessionPendingQueue(h.sessionID).hasDeferred() {
		t.Fatal("deferred wake remained queued after read recovery exhaustion")
	}
	if got := h.promptCount.Load(); got != 0 {
		t.Fatalf("prompts during failed final recheck = %d, want 0", got)
	}
	if got := exhausted.Load(); got != 1 {
		t.Fatalf("OnReadRecoveryExhausted calls = %d, want 1", got)
	}
	wantFailures := int32(1 + h.loop.Nudges.maxReadRetryAttempts)
	if got := finalRecheckFailures.Load(); got != wantFailures {
		t.Fatalf("final recheck failures = %d, want %d (initial + %d retries)", got, wantFailures, h.loop.Nudges.maxReadRetryAttempts)
	}
	h.mu.Lock()
	totalReads := h.readCount
	h.mu.Unlock()
	if totalReads > 30 {
		t.Fatalf("total reads = %d, expected bounded recovery without tight loop", totalReads)
	}
}

func TestWakeAdmissionPredicate_TwoSiblingsInSameRetryBatchExhaustOnceWithoutStranding(t *testing.T) {
	ctx := t.Context()
	h := newWholeSetHarness(t, "sess-admit-two-sib")
	h.loop.Nudges.retryBaseDelay = 10 * time.Millisecond
	h.loop.Nudges.maxReadRetryAttempts = 2

	var exhausted atomic.Int32
	exhaustedCh := make(chan error, 4)
	deps := h.loop.Nudges.loopDeps()
	deps.OnReadRecoveryExhausted = func(_ context.Context, _ string, err error) {
		exhausted.Add(1)
		select {
		case exhaustedCh <- err:
		default:
		}
	}
	h.loop.Nudges.setDeps(deps)

	persistentErr := errors.New("persistent delivery read failure")
	h.setReading(workeroutcomes.ParentReading{CoordinatorSessionID: h.sessionID, Known: false}, persistentErr)

	// Enqueue two distinct wakes into the same retry episode.
	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})

	select {
	case err := <-exhaustedCh:
		if !errors.Is(err, persistentErr) {
			t.Fatalf("exhaustion err = %v, want %v", err, persistentErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("two-sibling retry batch did not exhaust within 3s")
	}

	waitForRetryQuiescent(t, ctx, h)
	if h.loop.Nudges.readRetryArmed(h.sessionID) {
		t.Fatal("read retry timer remained armed after exhaustion")
	}
	if got := exhausted.Load(); got != 1 {
		t.Fatalf("OnReadRecoveryExhausted calls = %d, want 1", got)
	}
	if got := h.promptCount.Load(); got != 0 {
		t.Fatalf("prompts = %d, want 0", got)
	}
}

func TestWakeAdmissionPredicate_ReadRetryExhaustionPreservesUnrelatedWorkerDeferral(t *testing.T) {
	ctx := t.Context()
	h := newWholeSetHarness(t, "sess-admit-preserve")
	h.loop.Nudges.retryBaseDelay = 10 * time.Millisecond
	h.loop.Nudges.maxReadRetryAttempts = 2

	var exhausted atomic.Int32
	exhaustedCh := make(chan error, 4)
	deps := h.loop.Nudges.loopDeps()
	deps.OnReadRecoveryExhausted = func(_ context.Context, _ string, err error) {
		exhausted.Add(1)
		select {
		case exhaustedCh <- err:
		default:
		}
	}
	h.loop.Nudges.setDeps(deps)

	// 1. Defer an unrelated ordinary wake while a worker is running.
	h.setReading(runningWorkerReading(h.projectID, h.sessionID, false, false), nil)
	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
	h.loop.Turns.WaitForAsyncTurns(ctx)
	if !h.loop.Nudges.sessionPendingQueue(h.sessionID).hasDeferred() {
		t.Fatal("expected unrelated worker deferral in deferred queue")
	}

	// 2. Trigger a separate read-retry episode that exhausts.
	persistentErr := errors.New("store read failure during second wake")
	h.setReading(workeroutcomes.ParentReading{CoordinatorSessionID: h.sessionID, Known: false}, persistentErr)
	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})

	select {
	case <-exhaustedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("read recovery did not exhaust within 3s")
	}
	testutil.WaitFor(t, "read retry callback completion after exhaustion", func() bool {
		return !h.loop.Nudges.sessionPendingQueue(h.sessionID).retry.hasPending()
	})
	h.loop.Turns.WaitForAsyncTurns(ctx)

	if !h.loop.Nudges.sessionPendingQueue(h.sessionID).hasDeferred() {
		t.Fatal("read-retry exhaustion dropped unrelated worker-cycle deferral")
	}
	if got := exhausted.Load(); got != 1 {
		t.Fatalf("OnReadRecoveryExhausted calls = %d, want 1", got)
	}

	// 3. When the worker cycle later becomes eligible, the preserved wake delivers once.
	h.setReading(workeroutcomes.ParentReading{
		ProjectID:            h.projectID,
		CoordinatorSessionID: h.sessionID,
		Known:                true,
		Generation:           2,
	}, nil)
	h.loop.Nudges.DrainPending(ctx, h.sessionID)
	h.loop.Turns.WaitForAsyncTurns(ctx)

	if got := h.promptCount.Load(); got != 1 {
		t.Fatalf("preserved unrelated wake prompt count = %d, want 1", got)
	}
	if h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
		t.Fatal("expected clean drain after preserved wake delivered")
	}
}

func TestWakeAdmissionPredicate_FinalRetrySettlementDrainsEligibleDeferralAutomatically(t *testing.T) {
	t.Run("eligible_at_final_retry_settlement_drains_automatically", checkAutomaticDeferredDrain)
	t.Run("no_premature_delivery_during_overlapping_retries", checkOverlappingRetryDrain)
}

func checkAutomaticDeferredDrain(t *testing.T) {
	ctx := t.Context()
	h := newWholeSetHarness(t, "sess-admit-auto-drain")
	h.loop.Nudges.retryBaseDelay = 10 * time.Millisecond
	h.loop.Nudges.maxReadRetryAttempts = 1

	var exhausted atomic.Int32
	var promptFinished atomic.Bool
	var quiescentAfterDelivery atomic.Int32

	deps := h.loop.Nudges.loopDeps()
	deps.OnReadRecoveryExhausted = func(_ context.Context, _ string, _ error) {
		h.setReading(workeroutcomes.ParentReading{
			ProjectID:            h.projectID,
			CoordinatorSessionID: h.sessionID,
			Known:                true,
			Generation:           2,
		}, nil)
		exhausted.Add(1)
	}
	deps.OnLoopQuiescent = func(_ context.Context, _ string) {
		if promptFinished.Load() {
			quiescentAfterDelivery.Add(1)
		}
	}
	h.loop.Nudges.setDeps(deps)

	turnDeps := h.loop.Turns.loopDeps()
	baseRunPrompt := turnDeps.RunPrompt
	turnDeps.RunPrompt = func(runCtx context.Context, in HostWakeActionableInput) (*promptresult.Result, error) {
		res, err := baseRunPrompt(runCtx, in)
		promptFinished.Store(true)
		return res, err
	}
	h.loop.Turns.setDeps(turnDeps)

	// Defer an unrelated ordinary wake while a worker is running.
	h.setReading(runningWorkerReading(h.projectID, h.sessionID, false, false), nil)
	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
	h.loop.Turns.WaitForAsyncTurns(ctx)
	if !h.loop.Nudges.sessionPendingQueue(h.sessionID).hasDeferred() {
		t.Fatal("expected unrelated worker deferral in deferred queue")
	}

	// Trigger a separate read-retry episode that becomes eligible at final settlement.
	h.setReading(workeroutcomes.ParentReading{CoordinatorSessionID: h.sessionID, Known: false}, errors.New("transient read failure"))
	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})

	testutil.WaitFor(t, "read recovery exhaustion at final retry settlement", func() bool {
		return exhausted.Load() >= 1
	})
	// No manual DrainPending or unrelated trigger: final retry settlement must drain automatically.
	testutil.WaitFor(t, "eligible deferred wake drained automatically and loop quiescent", func() bool {
		return promptFinished.Load() && quiescentAfterDelivery.Load() >= 1 && !h.loop.Nudges.HasPendingLoopWakes(h.sessionID) && !h.loop.Turns.Busy()
	})
	h.loop.Turns.WaitForAsyncTurns(ctx)

	if got := exhausted.Load(); got != 1 {
		t.Fatalf("OnReadRecoveryExhausted calls = %d, want 1", got)
	}
	if got := h.promptCount.Load(); got != 1 {
		t.Fatalf("automatic drain prompt count = %d, want 1", got)
	}
	if h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
		t.Fatal("expected no pending loop wakes after automatic deferred drain")
	}
	if h.loop.Nudges.sessionPendingQueue(h.sessionID).hasDeferred() {
		t.Fatal("deferred queue still non-empty after automatic drain")
	}
}

func checkOverlappingRetryDrain(t *testing.T) {
	ctx := t.Context()
	h := newWholeSetHarness(t, "sess-admit-overlap")
	h.loop.Nudges.retryBaseDelay = 10 * time.Millisecond
	h.loop.Nudges.maxReadRetryAttempts = 2

	persistentErr := errors.New("overlapping retry read failure")
	releaseFirstRetry := make(chan struct{})
	var releaseOnce sync.Once
	releaseFirst := func() {
		releaseOnce.Do(func() {
			close(releaseFirstRetry)
		})
	}
	t.Cleanup(releaseFirst)

	var phase atomic.Int32 // 0=worker running, 1=read errors, 2=eligible
	var firstRetryEntered atomic.Bool
	var exhausted atomic.Int32
	var promptFinished atomic.Bool
	var quiescentAfterDelivery atomic.Int32

	nudgeDeps := h.loop.Nudges.loopDeps()
	nudgeDeps.OnReadRecoveryExhausted = func(_ context.Context, _ string, _ error) {
		phase.Store(2)
		exhausted.Add(1)
	}
	nudgeDeps.OnLoopQuiescent = func(_ context.Context, _ string) {
		if promptFinished.Load() {
			quiescentAfterDelivery.Add(1)
		}
	}
	h.loop.Nudges.setDeps(nudgeDeps)

	turnDeps := h.loop.Turns.loopDeps()
	baseRunPrompt := turnDeps.RunPrompt
	turnDeps.RunPrompt = func(runCtx context.Context, in HostWakeActionableInput) (*promptresult.Result, error) {
		res, err := baseRunPrompt(runCtx, in)
		promptFinished.Store(true)
		return res, err
	}
	h.loop.Turns.setDeps(turnDeps)

	cycleDeps := h.loop.Cycles.loopDeps()
	cycleDeps.ParentWorkerReading = func(_ context.Context, _ *api.Session) (workeroutcomes.ParentReading, error) {
		switch phase.Load() {
		case 0:
			return runningWorkerReading(h.projectID, h.sessionID, false, false), nil
		case 1:
			st := &h.loop.Nudges.sessionPendingQueue(h.sessionID).retry
			st.mu.Lock()
			inFlight := st.inFlight
			st.mu.Unlock()
			if inFlight > 0 && firstRetryEntered.CompareAndSwap(false, true) {
				<-releaseFirstRetry
				return workeroutcomes.ParentReading{CoordinatorSessionID: h.sessionID, Known: false}, persistentErr
			}
			return workeroutcomes.ParentReading{CoordinatorSessionID: h.sessionID, Known: false}, persistentErr
		default:
			return workeroutcomes.ParentReading{
				ProjectID:            h.projectID,
				CoordinatorSessionID: h.sessionID,
				Known:                true,
				Generation:           2,
			}, nil
		}
	}
	h.loop.Cycles.setDeps(cycleDeps)

	// 1. Defer an unrelated ordinary wake while a worker is running.
	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
	h.loop.Turns.WaitForAsyncTurns(ctx)
	if !h.loop.Nudges.sessionPendingQueue(h.sessionID).hasDeferred() {
		t.Fatal("expected unrelated worker deferral in deferred queue")
	}

	// 2. Start retry 1 and hold it in flight (st.inFlight == 1, st.armed == false).
	phase.Store(1)
	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	testutil.WaitFor(t, "first retry entered in-flight delivery", firstRetryEntered.Load)

	// 3. Arm an overlapping retry 2 (st.inFlight reaches 2) that exhausts and flips eligibility.
	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
	testutil.WaitFor(t, "overlapping second retry exhausted", func() bool {
		return exhausted.Load() >= 1
	})

	// Wait for retry 2 to decrement st.inFlight (2 -> 1) while retry 1 remains held.
	st := &h.loop.Nudges.sessionPendingQueue(h.sessionID).retry
	testutil.WaitFor(t, "overlapping second retry exits while first remains in flight", func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.inFlight == 1 && !st.armed
	})
	h.loop.Turns.WaitForAsyncTurns(ctx)
	if got := h.promptCount.Load(); got != 0 {
		t.Fatalf("premature delivery while overlapping retry still in flight: prompts = %d", got)
	}
	if !h.loop.Nudges.sessionPendingQueue(h.sessionID).hasDeferred() {
		t.Fatal("deferred wake drained prematurely while overlapping retry remained in flight")
	}
	if got := quiescentAfterDelivery.Load(); got != 0 {
		t.Fatalf("post-delivery quiescence observed before release: %d", got)
	}

	// 4. Release retry 1 (st.inFlight 1 -> 0); automatic drain must now deliver once and quiesce.
	releaseFirst()
	testutil.WaitFor(t, "deferred wake drained automatically and loop quiescent after final retry", func() bool {
		return promptFinished.Load() && quiescentAfterDelivery.Load() >= 1 && !h.loop.Nudges.HasPendingLoopWakes(h.sessionID) && !h.loop.Turns.Busy()
	})
	h.loop.Turns.WaitForAsyncTurns(ctx)

	if got := exhausted.Load(); got != 1 {
		t.Fatalf("OnReadRecoveryExhausted calls = %d, want 1", got)
	}
	if got := h.promptCount.Load(); got != 1 {
		t.Fatalf("automatic drain prompt count = %d, want 1", got)
	}
	if h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
		t.Fatal("expected no pending loop wakes after final overlapping retry settled")
	}
}

func TestWakeAdmissionPredicate_LaterIndependentWakeRecoversWithoutInterveningPrompt(t *testing.T) {
	ctx := t.Context()
	h := newWholeSetHarness(t, "sess-admit-later")
	h.loop.Nudges.retryBaseDelay = 10 * time.Millisecond
	h.loop.Nudges.maxReadRetryAttempts = 2

	var exhausted atomic.Int32
	exhaustedCh := make(chan error, 4)
	deps := h.loop.Nudges.loopDeps()
	deps.OnReadRecoveryExhausted = func(_ context.Context, _ string, err error) {
		exhausted.Add(1)
		select {
		case exhaustedCh <- err:
		default:
		}
	}
	h.loop.Nudges.setDeps(deps)

	// Episode 1 exhausts under a persistent read failure with 0 successful prompts.
	h.setReading(workeroutcomes.ParentReading{CoordinatorSessionID: h.sessionID, Known: false}, errors.New("episode 1 outage"))
	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
	select {
	case <-exhaustedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("episode 1 did not exhaust within 3s")
	}
	waitForRetryQuiescent(t, ctx, h)
	if got := h.promptCount.Load(); got != 0 {
		t.Fatalf("episode 1 prompts = %d, want 0", got)
	}

	// Episode 2: with NO intervening successful prompt, a later independent wake hits
	// 1 transient failure and then recovers on its retry.
	var ep2Reads atomic.Int32
	h.mu.Lock()
	h.onRead = func(_ int) {
		if ep2Reads.Add(1) == 1 {
			h.setReading(workeroutcomes.ParentReading{CoordinatorSessionID: h.sessionID, Known: false}, errors.New("episode 2 transient"))
		} else {
			h.setReading(workeroutcomes.ParentReading{
				ProjectID:            h.projectID,
				CoordinatorSessionID: h.sessionID,
				Known:                true,
				Generation:           2,
			}, nil)
		}
	}
	h.mu.Unlock()

	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if h.promptCount.Load() == 1 && !h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.loop.Turns.WaitForAsyncTurns(ctx)

	if got := h.promptCount.Load(); got != 1 {
		t.Fatalf("episode 2 recovered prompt count = %d, want 1", got)
	}
	if got := exhausted.Load(); got != 1 {
		t.Fatalf("OnReadRecoveryExhausted calls = %d, want 1 (episode 2 should not exhaust)", got)
	}
	if h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
		t.Fatal("episode 2 left pending wakes after recovery")
	}
}

func TestWakeAdmissionPredicate_TwoSiblingsRecoverOnLastRetryAndStayVisibleDuringBlockedRead(t *testing.T) {
	ctx := t.Context()
	h := newWholeSetHarness(t, "sess-admit-last-retry")
	h.loop.Nudges.retryBaseDelay = 10 * time.Millisecond
	h.loop.Nudges.maxReadRetryAttempts = 2

	var exhausted atomic.Int32
	deps := h.loop.Nudges.loopDeps()
	deps.OnReadRecoveryExhausted = func(_ context.Context, _ string, _ error) {
		exhausted.Add(1)
	}
	h.loop.Nudges.setDeps(deps)

	// Initial delivery fails for both siblings (2 reads), retry 1 fails for both siblings
	// (reads 3 and 4; sibling 1 arms retry 2 at attempt=2, sibling 2 must join without
	// exhausting!), and retry 2 blocks on a barrier during read 5 so we prove
	// HasPendingLoopWakes stays true during the callback's blocked read, then succeeds.
	read5Entered := make(chan struct{})
	releaseRead5 := make(chan struct{})
	var read5Once atomic.Bool
	h.mu.Lock()
	h.onRead = func(attempt int) {
		if attempt <= 4 {
			h.setReading(workeroutcomes.ParentReading{CoordinatorSessionID: h.sessionID, Known: false}, errors.New("transient outage"))
			return
		}
		if attempt == 5 && read5Once.CompareAndSwap(false, true) {
			close(read5Entered)
			<-releaseRead5
		}
		h.setReading(workeroutcomes.ParentReading{
			ProjectID:            h.projectID,
			CoordinatorSessionID: h.sessionID,
			Known:                true,
			Generation:           2,
		}, nil)
	}
	h.mu.Unlock()

	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})

	select {
	case <-read5Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("did not reach final retry callback read 5 within 3s")
	}
	if !h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
		close(releaseRead5)
		t.Fatal("HasPendingLoopWakes reported false while retry callback read was blocked")
	}
	close(releaseRead5)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if h.promptCount.Load() >= 2 && !h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.loop.Turns.WaitForAsyncTurns(ctx)

	if got := exhausted.Load(); got != 0 {
		t.Fatalf("OnReadRecoveryExhausted calls = %d, want 0 (both siblings should recover on final retry)", got)
	}
	if got := h.promptCount.Load(); got != 2 {
		t.Fatalf("recovered sibling prompts = %d, want 2", got)
	}
	if h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
		t.Fatal("HasPendingLoopWakes remained true after both siblings recovered")
	}
}

func TestWakeAdmissionPredicate_FreshWakeDuringBlockedExhaustionNotificationRecovers(t *testing.T) {
	ctx := t.Context()
	h := newWholeSetHarness(t, "sess-admit-blocked-notify")
	h.loop.Nudges.retryBaseDelay = 10 * time.Millisecond
	h.loop.Nudges.maxReadRetryAttempts = 2

	var exhausted atomic.Int32
	exhaustEntered := make(chan struct{})
	releaseExhaust := make(chan struct{})
	var enterOnce atomic.Bool
	deps := h.loop.Nudges.loopDeps()
	deps.OnReadRecoveryExhausted = func(_ context.Context, _ string, _ error) {
		exhausted.Add(1)
		if enterOnce.CompareAndSwap(false, true) {
			close(exhaustEntered)
			<-releaseExhaust
		}
	}
	h.loop.Nudges.setDeps(deps)

	var wakeMu sync.Mutex
	var deliveredWakes []anchor.ID
	turnDeps := h.loop.Turns.loopDeps()
	origRunPrompt := turnDeps.RunPrompt
	turnDeps.RunPrompt = func(runCtx context.Context, in HostWakeActionableInput) (*promptresult.Result, error) {
		wakeMu.Lock()
		deliveredWakes = append(deliveredWakes, in.Wake)
		wakeMu.Unlock()
		if origRunPrompt != nil {
			return origRunPrompt(runCtx, in)
		}
		return &promptresult.Result{}, nil
	}
	h.loop.Turns.setDeps(turnDeps)

	// Episode 1 has two siblings that fail persistently until sibling 1 triggers
	// OnReadRecoveryExhausted (blocked on exhaustEntered while st.inFlight > 0).
	h.setReading(workeroutcomes.ParentReading{CoordinatorSessionID: h.sessionID, Known: false}, errors.New("episode 1 persistent"))
	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})

	select {
	case <-exhaustEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("did not enter OnReadRecoveryExhausted within 3s")
	}

	// While OnReadRecoveryExhausted is blocked (st.inFlight > 0), submit a fresh
	// independent wake that hits 1 transient failure, then let storage recover.
	var ep2FirstFail atomic.Bool
	h.mu.Lock()
	h.onRead = func(_ int) {
		if ep2FirstFail.Load() {
			h.setReading(workeroutcomes.ParentReading{
				ProjectID:            h.projectID,
				CoordinatorSessionID: h.sessionID,
				Known:                true,
				Generation:           3,
			}, nil)
		}
	}
	h.mu.Unlock()

	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
	ep2FirstFail.Store(true)
	close(releaseExhaust)

	testutil.WaitFor(t, "fresh wake recovered after blocked exhaustion notification", func() bool {
		return h.promptCount.Load() == 1 && !h.loop.Nudges.HasPendingLoopWakes(h.sessionID)
	})
	h.loop.Turns.WaitForAsyncTurns(ctx)

	if got := exhausted.Load(); got != 1 {
		t.Fatalf("OnReadRecoveryExhausted calls = %d, want 1", got)
	}
	if got := h.promptCount.Load(); got != 1 {
		t.Fatalf("recovered prompt count = %d, want 1", got)
	}
	wakeMu.Lock()
	gotWakes := append([]anchor.ID(nil), deliveredWakes...)
	wakeMu.Unlock()
	if len(gotWakes) != 1 || gotWakes[0] != anchor.LoopWake {
		t.Fatalf("delivered wakes = %v, want [%s] only (stale PhaseAdvanced sibling must not deliver)", gotWakes, anchor.LoopWake)
	}
}

func TestWakeAdmissionPredicate_ClearPendingPropagatesReasonAndPreventsResurrection(t *testing.T) {
	for _, reason := range []api.WakeReason{api.WakeReasonRewound, api.WakeReasonPromptInterrupted} {
		t.Run("armed_"+string(reason), func(t *testing.T) {
			ctx := t.Context()
			h := newWholeSetHarness(t, "sess-admit-clear-armed-"+string(reason))
			h.loop.Nudges.retryBaseDelay = 200 * time.Millisecond
			h.loop.Nudges.maxReadRetryAttempts = 3

			var exhausted atomic.Int32
			deps := h.loop.Nudges.loopDeps()
			deps.OnReadRecoveryExhausted = func(_ context.Context, _ string, _ error) {
				exhausted.Add(1)
			}
			h.loop.Nudges.setDeps(deps)

			h.setReading(workeroutcomes.ParentReading{CoordinatorSessionID: h.sessionID, Known: false}, errors.New("transient"))
			ticket := h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
			if !h.loop.Nudges.readRetryArmed(h.sessionID) {
				t.Fatal("expected armed read retry before ClearPending")
			}

			h.loop.Nudges.ClearPending(h.sessionID, reason)

			res, err := ticket.Await(ctx)
			if err != nil || res.State != api.WakeStateDropped || res.Reason != reason {
				t.Fatalf("armed retry ticket after ClearPending(%s) = (%+v, %v), want dropped/%s", reason, res, err, reason)
			}
			if h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
				t.Fatal("HasPendingLoopWakes remained true after ClearPending")
			}
			if got := exhausted.Load(); got != 0 {
				t.Fatalf("exhaustion calls after ClearPending = %d, want 0", got)
			}
		})

		t.Run("blocked_read_"+string(reason), func(t *testing.T) {
			ctx := t.Context()
			h := newWholeSetHarness(t, "sess-admit-clear-blk-"+string(reason))
			h.loop.Nudges.retryBaseDelay = 10 * time.Millisecond
			h.loop.Nudges.maxReadRetryAttempts = 2

			var exhausted atomic.Int32
			deps := h.loop.Nudges.loopDeps()
			deps.OnReadRecoveryExhausted = func(_ context.Context, _ string, _ error) {
				exhausted.Add(1)
			}
			h.loop.Nudges.setDeps(deps)

			// Initial delivery fails (read 1) and arms retry 1. Retry 1's callback blocks on
			// read 2 until ClearPending runs, then returns an error (trying to re-enter deferForReadRetry).
			read2Entered := make(chan struct{})
			releaseRead2 := make(chan struct{})
			var read2Once atomic.Bool
			h.mu.Lock()
			h.onRead = func(attempt int) {
				if attempt == 1 {
					h.setReading(workeroutcomes.ParentReading{CoordinatorSessionID: h.sessionID, Known: false}, errors.New("initial outage"))
					return
				}
				if attempt == 2 && read2Once.CompareAndSwap(false, true) {
					close(read2Entered)
					<-releaseRead2
					h.setReading(workeroutcomes.ParentReading{CoordinatorSessionID: h.sessionID, Known: false}, errors.New("post-cancel error"))
					return
				}
				h.setReading(workeroutcomes.ParentReading{
					ProjectID:            h.projectID,
					CoordinatorSessionID: h.sessionID,
					Known:                true,
					Generation:           2,
				}, nil)
			}
			h.mu.Unlock()

			oldTicket := h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
			select {
			case <-read2Entered:
			case <-time.After(3 * time.Second):
				t.Fatal("did not enter blocked retry read 2 within 3s")
			}

			// Cancel while retry callback is blocked in the read.
			h.loop.Nudges.ClearPending(h.sessionID, reason)
			close(releaseRead2)

			res, err := oldTicket.Await(ctx)
			if err != nil || res.State != api.WakeStateDropped || res.Reason != reason {
				t.Fatalf("blocked retry ticket after ClearPending(%s) = (%+v, %v), want dropped/%s", reason, res, err, reason)
			}
			if h.loop.Nudges.readRetryArmed(h.sessionID) {
				t.Fatal("canceled blocked retry resurrected a fresh retry timer")
			}
			if got := exhausted.Load(); got != 0 {
				t.Fatalf("canceled blocked retry triggered OnReadRecoveryExhausted = %d, want 0", got)
			}
			if got := h.promptCount.Load(); got != 0 {
				t.Fatalf("canceled blocked retry triggered prompt = %d, want 0", got)
			}

			// Fresh successor wake after ClearPending delivers normally.
			_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
			testutil.WaitFor(t, "successor wake delivered normally after ClearPending", func() bool {
				return h.promptCount.Load() == 1 && !h.loop.Nudges.HasPendingLoopWakes(h.sessionID)
			})
			h.loop.Turns.WaitForAsyncTurns(ctx)
			if got := exhausted.Load(); got != 0 {
				t.Fatalf("unexpected exhaustion against successor = %d, want 0", got)
			}
		})
	}
}

func TestWakeAdmissionPredicate_ClearPendingDuringBlockedRead1NeverEnrollsRetry(t *testing.T) {
	for _, reason := range []api.WakeReason{api.WakeReasonRewound, api.WakeReasonPromptInterrupted} {
		t.Run("blocked_read1_persistent_error_"+string(reason), func(t *testing.T) {
			ctx := t.Context()
			h := newWholeSetHarness(t, "sess-admit-clear-r1-"+string(reason))
			h.loop.Nudges.retryBaseDelay = 10 * time.Millisecond
			h.loop.Nudges.maxReadRetryAttempts = 2

			var exhausted atomic.Int32
			deps := h.loop.Nudges.loopDeps()
			deps.OnReadRecoveryExhausted = func(_ context.Context, _ string, _ error) {
				exhausted.Add(1)
			}
			h.loop.Nudges.setDeps(deps)

			// Initial delivery (read 1) blocks on a barrier; ClearPending closes the
			// original queue during read 1, then read 1 returns a persistent error.
			read1Entered := make(chan struct{})
			releaseRead1 := make(chan struct{})
			var read1Once atomic.Bool
			var allowSuccessor atomic.Bool
			h.mu.Lock()
			h.onRead = func(_ int) {
				if read1Once.CompareAndSwap(false, true) {
					close(read1Entered)
					<-releaseRead1
					h.setReading(workeroutcomes.ParentReading{CoordinatorSessionID: h.sessionID, Known: false}, errors.New("persistent read 1 failure"))
					return
				}
				if allowSuccessor.Load() {
					h.setReading(workeroutcomes.ParentReading{
						ProjectID:            h.projectID,
						CoordinatorSessionID: h.sessionID,
						Known:                true,
						Generation:           2,
					}, nil)
					return
				}
				h.setReading(workeroutcomes.ParentReading{CoordinatorSessionID: h.sessionID, Known: false}, errors.New("persistent read 1 failure"))
			}
			h.mu.Unlock()

			ticketCh := make(chan *actionoutcome.Ticket, 1)
			go func() {
				ticketCh <- h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
			}()

			select {
			case <-read1Entered:
			case <-time.After(3 * time.Second):
				t.Fatal("did not enter blocked initial read 1 within 3s")
			}

			h.loop.Nudges.ClearPending(h.sessionID, reason)
			close(releaseRead1)

			oldTicket := <-ticketCh
			res, err := oldTicket.Await(ctx)
			if err != nil || res.State != api.WakeStateDropped || res.Reason != reason {
				t.Fatalf("read-1 canceled ticket after ClearPending(%s) = (%+v, %v), want dropped/%s", reason, res, err, reason)
			}
			if h.loop.Nudges.readRetryArmed(h.sessionID) {
				t.Fatal("read-1 late error enrolled a fresh retry after ClearPending")
			}
			if h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
				t.Fatal("HasPendingLoopWakes remained true after read-1 cancellation")
			}
			if got := exhausted.Load(); got != 0 {
				t.Fatalf("read-1 canceled wake triggered OnReadRecoveryExhausted = %d, want 0", got)
			}
			if got := h.promptCount.Load(); got != 0 {
				t.Fatalf("read-1 canceled wake triggered prompt = %d, want 0", got)
			}

			// Fresh successor wake after ClearPending delivers normally.
			allowSuccessor.Store(true)
			_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
			testutil.WaitFor(t, "successor wake delivered after read-1 ClearPending", func() bool {
				return h.promptCount.Load() == 1 && !h.loop.Nudges.HasPendingLoopWakes(h.sessionID)
			})
			h.loop.Turns.WaitForAsyncTurns(ctx)
			if got := exhausted.Load(); got != 0 {
				t.Fatalf("unexpected exhaustion against successor = %d, want 0", got)
			}
		})
	}
}

// A wake whose turn did not open for a failed read opens it once the read
// works, and spends its place in the budget once.
func TestAWakeKeepsItsTurnUntilTheWorkflowIsRead(t *testing.T) {
	h := newWholeSetHarness(t, "sess-unread-workflow")
	h.loop.Nudges.retryBaseDelay = time.Millisecond
	deps := h.loop.Turns.loopDeps()
	opened := make(chan struct{}, 1)
	var asked atomic.Int32
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		if asked.Add(1) < 3 {
			return nil, &noticeerr.UnreadError{Fact: "workflow run", Cause: errors.New("store cannot be read")}
		}
		opened <- struct{}{}
		return &promptresult.Result{}, nil
	}
	h.loop.Turns.setDeps(deps)
	_ = h.loop.Nudges.Nudge(t.Context(), h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
	select {
	case <-opened:
	case <-t.Context().Done():
	}
	waitForRetryQuiescent(t, t.Context(), h)
	spent := 0
	h.loop.Admission.budget.Range(func(_, count any) bool { spent += count.(int); return true })
	if asked.Load() != 3 || spent != 1 {
		t.Fatalf("turn asked for %d times, budget spent %d times", asked.Load(), spent)
	}
}
