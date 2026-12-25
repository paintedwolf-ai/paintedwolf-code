package turnsettlement

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func hasRetryRequested(svc *Service, sessionID string) bool {
	svc.deferredTurnSettlement.mu.Lock()
	defer svc.deferredTurnSettlement.mu.Unlock()
	return svc.deferredTurnSettlement.retryRequested[sessionID]
}

type contendedHandoffState struct {
	unlock       func()
	err1         error
	keepChecking bool
}

// prepareContendedDeferredHandoff drives a busy deferred turn through the held
// prompt lock, pending non-actionable wake, pass-1 settlePendingLocked restore,
// and contending OnLoopQuiescent -> SettlePending callback until both the
// deferred entry and its post-unlock retry obligation are established.
func prepareContendedDeferredHandoff(
	t *testing.T,
	h *quiescenceHarness,
	predCtx context.Context,
) contendedHandoffState {
	t.Helper()
	lock := h.promptMutex.Acquire(h.sess.ID)
	lock.Lock()
	var unlockOnce sync.Once
	unlock := func() { unlockOnce.Do(lock.Unlock) }
	t.Cleanup(unlock)

	rawFinishExec := h.rt.CoordinatorLoop().Admission.BeginPromptExecution(predCtx, h.sess.ID)
	var finishOnce sync.Once
	finishExec := func() { finishOnce.Do(rawFinishExec) }
	t.Cleanup(finishExec)

	h.svc.Begin(h.sess.ID)
	_ = h.rt.CoordinatorLoop().Nudges.Nudge(predCtx, h.sess.ID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	if !h.rt.CoordinatorLoop().Nudges.HasPendingLoopWakes(h.sess.ID) {
		t.Fatal("expected pending loop wake while predecessor turn active")
	}

	testutil.FailErr(t, "finish deferred busy turn", h.svc.Finish(predCtx, h.sess.ID, false, true, ""))
	if !h.svc.Pending(h.sess.ID) {
		t.Fatal("expected deferred quiescence entry after Finish")
	}

	err1, keepChecking := h.svc.settlePendingLocked(context.WithoutCancel(predCtx), h.sess.ID)
	testutil.FailErr(t, "locked pass 1 observing pending wake", err1)
	if !keepChecking || !h.svc.Pending(h.sess.ID) {
		t.Fatalf("expected locked pass 1 to restore entry with keepChecking=true, got keepChecking=%t pending=%t",
			keepChecking, h.svc.Pending(h.sess.ID))
	}
	if hasRetryRequested(h.svc, h.sess.ID) {
		t.Fatal("expected retry obligation to be unset before contending quiescence")
	}

	quiesceContended := make(chan struct{}, 1)
	*h.onQuiesce = func(context.Context, string) {
		select {
		case quiesceContended <- struct{}{}:
		default:
		}
	}

	// Strictly after pass 1 observed the pending wake and while the prompt lock
	// is still held, release execution so the real async drain drops the stale
	// wake and OnLoopQuiescent -> SettlePending contends on the held lock.
	finishExec()
	select {
	case <-quiesceContended:
	case <-t.Context().Done():
		t.Fatal("real OnLoopQuiescent callback did not contend while prompt lock was held")
	}
	h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(t.Context())
	*h.onQuiesce = nil

	if h.rt.CoordinatorLoop().Nudges.HasPendingLoopWakes(h.sess.ID) {
		t.Fatal("expected stale wake to be drained before handoff")
	}
	if h.rt.CoordinatorLoop().Turns.Busy() {
		t.Fatal("expected async turn registry to be drained after stale wake")
	}
	if !h.svc.Pending(h.sess.ID) {
		t.Fatal("expected deferred entry to remain pending after contended quiescence")
	}
	if !hasRetryRequested(h.svc, h.sess.ID) {
		t.Fatal("expected retry obligation to be recorded before introducing successor")
	}
	stillBusy, err := h.store.Sessions.Get(t.Context(), h.sess.ID)
	testutil.FailErr(t, "read session before lock release", err)
	if stillBusy.Status != api.SessionStatusBusy {
		t.Fatalf("session status before lock release = %s, want busy", stillBusy.Status)
	}
	if got := collectIdleEvents(t, h.eventCh); len(got) != 0 {
		t.Fatalf("unexpected premature idle events before handoff: %+v", got)
	}

	return contendedHandoffState{
		unlock:       unlock,
		err1:         err1,
		keepChecking: keepChecking,
	}
}

func assertSingleIdlePublication(
	t *testing.T,
	h *quiescenceHarness,
	want api.SessionIdleDisposition,
) {
	t.Helper()
	idle := collectIdleEvents(t, h.eventCh)
	if len(idle) != 1 || idle[0].ID != h.sess.ID || idle[0].IdleDisposition != want {
		t.Fatalf("idle events = %+v, want one %s event for %s", idle, want, h.sess.ID)
	}
}

func assertSuccessorHeldActive(
	t *testing.T,
	h *quiescenceHarness,
	promptCalls *atomic.Int32,
	successorWorkCompleted *atomic.Bool,
) {
	t.Helper()
	if got := collectIdleEvents(t, h.eventCh); len(got) != 0 {
		t.Fatalf("unexpected early idle events while successor active: %+v", got)
	}
	whileActive, err := h.store.Sessions.Get(t.Context(), h.sess.ID)
	testutil.FailErr(t, "read session while successor active", err)
	if whileActive.Status != api.SessionStatusBusy {
		t.Fatalf("session status while successor active = %s, want busy", whileActive.Status)
	}
	if promptCalls.Load() != 1 {
		t.Fatalf("RunPrompt calls while successor active = %d, want 1", promptCalls.Load())
	}
	if successorWorkCompleted.Load() {
		t.Fatal("successor work completed before release barrier")
	}
	if !h.rt.CoordinatorLoop().Admission.PromptExecutionActive(h.sess.ID) {
		t.Fatal("expected successor prompt execution ownership to remain active")
	}
	if !h.rt.CoordinatorLoop().Turns.Active(h.sess.ID) || !h.rt.CoordinatorLoop().Turns.Busy() {
		t.Fatal("expected successor async turn to remain active in registry")
	}
	if got := h.svc.Disposition(true); got != api.SessionIdleDispositionTurnError {
		t.Fatalf("Disposition(true) after caller cancel = %q, want turn_error (not shutdown)", got)
	}
}

func assertSuccessorSettledIdle(
	t *testing.T,
	h *quiescenceHarness,
	promptCalls *atomic.Int32,
	successorWorkCompleted *atomic.Bool,
	successorSawCancel *atomic.Bool,
) {
	t.Helper()
	if successorSawCancel.Load() {
		t.Fatal("predecessor caller cancellation propagated to successor turn context")
	}
	if !successorWorkCompleted.Load() {
		t.Fatal("expected successor work to complete normally")
	}
	if promptCalls.Load() != 1 {
		t.Fatalf("final RunPrompt calls = %d, want 1", promptCalls.Load())
	}
	if h.rt.CoordinatorLoop().Admission.PromptExecutionActive(h.sess.ID) {
		t.Fatal("expected successor prompt execution ownership to be released")
	}
	if h.rt.CoordinatorLoop().Turns.Active(h.sess.ID) || h.rt.CoordinatorLoop().Turns.Busy() {
		t.Fatal("expected async turn registry to be drained after successor completion")
	}
	if h.svc.Pending(h.sess.ID) {
		t.Fatal("expected no pending deferred settlement after successor completion")
	}
	finalSess, err := h.store.Sessions.Get(t.Context(), h.sess.ID)
	testutil.FailErr(t, "read session after successor completion", err)
	if finalSess.Status != api.SessionStatusIdle {
		t.Fatalf("final session status = %s, want idle", finalSess.Status)
	}
	assertSingleIdlePublication(t, h, api.SessionIdleDispositionCompleted)
	if rec, ok := h.rt.CoordinatorLoop().Waits.ActiveSleepRecord(h.sess.ID); !ok || rec.Kind != loopwake.SleepHoldIdleAfterHost {
		t.Fatalf("expected idle-after-host sleep record after successor completion, got ok=%t rec=%+v", ok, rec)
	}
}

func TestQuiescenceSettlement_PredecessorCancelAcrossSuccessorBegin(t *testing.T) {
	cases := []struct {
		name                  string
		cancelBeforeSuccessor bool
	}{
		{name: "cancel predecessor before successor acquisition", cancelBeforeSuccessor: true},
		{name: "cancel predecessor after successor acquisition", cancelBeforeSuccessor: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doneSnap := progress.NewSnapshot("run-1", progress.Row{ID: "p1", Label: "done", State: progress.ProgressStateDone})
			var allowSuccessorWake atomic.Bool
			var promptCalls atomic.Int32
			var successorWorkCompleted atomic.Bool
			var successorSawCancel atomic.Bool
			var successorFinishErr error
			successorActive := make(chan struct{})
			releaseSuccessor := make(chan struct{})
			successorExited := make(chan struct{})

			var h *quiescenceHarness
			h = newQuiescenceHarness(
				t,
				doneSnap,
				func(context.Context, loopwake.HostWakeActionableInput) (api.WakeReason, error) {
					if allowSuccessorWake.Load() {
						return "", nil
					}
					return api.WakeReasonNonActionable, nil
				},
				func(runCtx context.Context, _ loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
					defer close(successorExited)
					promptCalls.Add(1)
					endSuccessor := h.rt.CoordinatorLoop().Admission.BeginPromptExecution(runCtx, h.sess.ID)
					h.svc.Begin(h.sess.ID)
					close(successorActive)

					select {
					case <-releaseSuccessor:
					case <-runCtx.Done():
						successorSawCancel.Store(true)
						endSuccessor()
						return nil, runCtx.Err()
					}
					if runCtx.Err() != nil {
						successorSawCancel.Store(true)
					}
					successorWorkCompleted.Store(true)
					successorFinishErr = h.svc.Finish(runCtx, h.sess.ID, false, true, "")
					endSuccessor()
					return &promptresult.Result{}, nil
				},
			)

			predCtx, predCancel := context.WithCancel(t.Context())
			defer predCancel()

			var releaseOnce sync.Once
			releaseSuccessorTurn := func() {
				releaseOnce.Do(func() { close(releaseSuccessor) })
			}
			defer func() {
				releaseSuccessorTurn()
				h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(context.Background())
			}()

			state := prepareContendedDeferredHandoff(t, h, predCtx)
			state.unlock()

			if tc.cancelBeforeSuccessor {
				predCancel()
				if predCtx.Err() != context.Canceled {
					t.Fatalf("predecessor ctx err = %v, want context.Canceled", predCtx.Err())
				}
			}

			// Admit the real successor, let it call Begin, and hold it active before
			// running the predecessor's outstanding post-unlock handoff and drain.
			allowSuccessorWake.Store(true)
			_ = h.rt.CoordinatorLoop().Nudges.Nudge(t.Context(), h.sess.ID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
			select {
			case <-successorActive:
			case <-t.Context().Done():
				t.Fatal("real successor never acquired execution and called Begin")
			}

			if h.svc.Pending(h.sess.ID) {
				t.Fatal("expected successor Begin to clear predecessor deferred entry")
			}
			if hasRetryRequested(h.svc, h.sess.ID) {
				t.Fatal("expected successor Begin to clear predecessor retry obligation")
			}

			if !tc.cancelBeforeSuccessor {
				predCancel()
				if predCtx.Err() != context.Canceled {
					t.Fatalf("predecessor ctx err = %v, want context.Canceled", predCtx.Err())
				}
			}

			// Run the predecessor's outstanding handoff and drain with the cancelled
			// predecessor context while the successor remains active.
			testutil.FailErr(t, "cancelled predecessor settlePendingAfterUnlock",
				h.svc.settlePendingAfterUnlock(predCtx, h.sess.ID, state.err1, state.keepChecking))
			testutil.FailErr(t, "cancelled predecessor Drain",
				h.svc.Drain(predCtx, h.sess.ID))

			assertSuccessorHeldActive(t, h, &promptCalls, &successorWorkCompleted)

			// Let the successor finish normally, then drain and join.
			releaseSuccessorTurn()
			select {
			case <-successorExited:
			case <-t.Context().Done():
				t.Fatal("successor turn did not exit after release")
			}
			testutil.FailErr(t, "finish successor turn", successorFinishErr)
			testutil.FailErr(t, "drain successor turn", h.svc.Drain(t.Context(), h.sess.ID))
			h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(t.Context())

			assertSuccessorSettledIdle(t, h, &promptCalls, &successorWorkCompleted, &successorSawCancel)
		})
	}
}

func TestQuiescenceSettlement_CancelledPredecessorWithdrawnWakeSettlesOnce(t *testing.T) {
	var promptCalls atomic.Int32
	doneSnap := progress.NewSnapshot("run-1", progress.Row{ID: "p1", Label: "done", State: progress.ProgressStateDone})
	h := newQuiescenceHarness(
		t,
		doneSnap,
		func(context.Context, loopwake.HostWakeActionableInput) (api.WakeReason, error) {
			return api.WakeReasonNonActionable, nil
		},
		func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			promptCalls.Add(1)
			return &promptresult.Result{}, nil
		},
	)

	predCtx, predCancel := context.WithCancel(t.Context())
	defer predCancel()

	state := prepareContendedDeferredHandoff(t, h, predCtx)
	state.unlock()
	predCancel()

	// Mirror Drain's context.WithoutCancel boundary into settlePendingAfterUnlock
	// so a lost retry obligation fails immediately rather than being masked by
	// a fresh Drain call.
	testutil.FailErr(t, "post-unlock handoff with cancelled predecessor",
		h.svc.settlePendingAfterUnlock(context.WithoutCancel(predCtx), h.sess.ID, state.err1, state.keepChecking))

	settled, err := h.store.Sessions.Get(t.Context(), h.sess.ID)
	testutil.FailErr(t, "read session after post-unlock handoff", err)
	if settled.Status != api.SessionStatusIdle {
		t.Fatalf("session status after post-unlock handoff = %s, want idle", settled.Status)
	}
	if h.svc.Pending(h.sess.ID) {
		t.Fatal("expected deferred entry to be cleared after post-unlock handoff")
	}
	if promptCalls.Load() != 0 {
		t.Fatalf("RunPrompt calls = %d, want 0", promptCalls.Load())
	}
	assertSingleIdlePublication(t, h, api.SessionIdleDispositionCompleted)
	if rec, ok := h.rt.CoordinatorLoop().Waits.ActiveSleepRecord(h.sess.ID); !ok || rec.Kind != loopwake.SleepHoldIdleAfterHost {
		t.Fatalf("expected idle-after-host sleep record, got ok=%t rec=%+v", ok, rec)
	}
	if got := h.svc.Disposition(true); got != api.SessionIdleDispositionTurnError {
		t.Fatalf("Disposition(true) after caller cancel = %q, want turn_error", got)
	}

	// Calling Drain with the cancelled predecessor context must be idempotent.
	testutil.FailErr(t, "idempotent Drain with cancelled predecessor", h.svc.Drain(predCtx, h.sess.ID))
	h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(t.Context())
	if got := collectIdleEvents(t, h.eventCh); len(got) != 0 {
		t.Fatalf("unexpected duplicate idle events on post-settlement Drain: %+v", got)
	}
	if h.rt.CoordinatorLoop().Turns.Busy() {
		t.Fatal("expected async turn registry to remain drained")
	}
}

func TestQuiescenceSettlement_CancelledCallerFinishAndDrainSettleOnce(t *testing.T) {
	var promptCalls atomic.Int32
	doneSnap := progress.NewSnapshot("run-1", progress.Row{ID: "p1", Label: "done", State: progress.ProgressStateDone})
	h := newQuiescenceHarness(
		t,
		doneSnap,
		func(context.Context, loopwake.HostWakeActionableInput) (api.WakeReason, error) {
			return api.WakeReasonNonActionable, nil
		},
		func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			promptCalls.Add(1)
			return &promptresult.Result{}, nil
		},
	)

	predCtx, predCancel := context.WithCancel(t.Context())
	finishExec := h.rt.CoordinatorLoop().Admission.BeginPromptExecution(predCtx, h.sess.ID)
	h.svc.Begin(h.sess.ID)
	_ = h.rt.CoordinatorLoop().Nudges.Nudge(predCtx, h.sess.ID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	predCancel()

	testutil.FailErr(t, "Finish with cancelled caller ctx", h.svc.Finish(predCtx, h.sess.ID, false, true, ""))
	finishExec()
	testutil.FailErr(t, "Drain with cancelled caller ctx", h.svc.Drain(predCtx, h.sess.ID))
	h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(t.Context())

	settled, err := h.store.Sessions.Get(t.Context(), h.sess.ID)
	testutil.FailErr(t, "read session after cancelled-caller Finish/Drain", err)
	if settled.Status != api.SessionStatusIdle {
		t.Fatalf("session status = %s, want idle", settled.Status)
	}
	if promptCalls.Load() != 0 {
		t.Fatalf("RunPrompt calls = %d, want 0", promptCalls.Load())
	}
	if h.rt.CoordinatorLoop().Turns.Busy() {
		t.Fatal("expected async turn registry to be drained")
	}
	assertSingleIdlePublication(t, h, api.SessionIdleDispositionCompleted)
}

func TestQuiescenceSettlement_CancelledPredecessorLiveObligationStaysBusy(t *testing.T) {
	openSnap := progress.NewSnapshot("run-1",
		progress.Row{ID: "p1", Label: "done", State: progress.ProgressStateDone},
		progress.Row{ID: "p2", Label: "still open", State: progress.ProgressStatePending},
	)
	var continuationCalls atomic.Int32
	var unexpectedWake atomic.Bool
	var h *quiescenceHarness
	h = newQuiescenceHarness(
		t,
		openSnap,
		func(context.Context, loopwake.HostWakeActionableInput) (api.WakeReason, error) {
			return api.WakeReasonNonActionable, nil
		},
		func(_ context.Context, in loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			if in.Wake != anchor.LoopWake {
				unexpectedWake.Store(true)
			}
			continuationCalls.Add(1)
			h.svc.Begin(h.sess.ID)
			return &promptresult.Result{}, nil
		},
	)

	predCtx, predCancel := context.WithCancel(t.Context())
	defer predCancel()

	state := prepareContendedDeferredHandoff(t, h, predCtx)
	state.unlock()
	predCancel()

	testutil.FailErr(t, "post-unlock handoff with live obligation",
		h.svc.settlePendingAfterUnlock(context.WithoutCancel(predCtx), h.sess.ID, state.err1, state.keepChecking))
	testutil.FailErr(t, "Drain with live obligation", h.svc.Drain(predCtx, h.sess.ID))
	h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(t.Context())

	if unexpectedWake.Load() {
		t.Fatal("expected live-obligation continuation to use anchor.LoopWake")
	}
	if continuationCalls.Load() != 1 {
		t.Fatalf("continuation RunPrompt calls = %d, want 1", continuationCalls.Load())
	}
	if h.svc.Pending(h.sess.ID) {
		t.Fatal("expected continuation Begin to clear deferred entry")
	}
	if h.rt.CoordinatorLoop().Turns.Busy() {
		t.Fatal("expected async turn registry to be drained")
	}
	stillBusy, err := h.store.Sessions.Get(t.Context(), h.sess.ID)
	testutil.FailErr(t, "read session with live obligation", err)
	if stillBusy.Status != api.SessionStatusBusy {
		t.Fatalf("session status = %s, want busy while live obligation remains", stillBusy.Status)
	}
	if got := collectIdleEvents(t, h.eventCh); len(got) != 0 {
		t.Fatalf("unexpected idle events while live obligation remains: %+v", got)
	}
}

func TestQuiescenceSettlement_HostShutdownReportsInterrupted(t *testing.T) {
	ctx := t.Context()
	doneSnap := progress.NewSnapshot("run-1", progress.Row{ID: "p1", Label: "done", State: progress.ProgressStateDone})
	h := newQuiescenceHarness(
		t,
		doneSnap,
		func(context.Context, loopwake.HostWakeActionableInput) (api.WakeReason, error) {
			return api.WakeReasonNonActionable, nil
		},
		func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			return &promptresult.Result{}, nil
		},
	)

	rawFinishExec := h.rt.CoordinatorLoop().Admission.BeginPromptExecution(ctx, h.sess.ID)
	var finishOnce sync.Once
	finishExec := func() { finishOnce.Do(rawFinishExec) }
	defer finishExec()
	h.svc.Begin(h.sess.ID)
	h.svc.BeginShutdown()

	if got := h.svc.Disposition(true); got != api.SessionIdleDispositionInterrupted {
		t.Fatalf("Disposition(true) during shutdown = %q, want interrupted", got)
	}
	if got := h.svc.Disposition(false); got != api.SessionIdleDispositionCompleted {
		t.Fatalf("Disposition(false) during shutdown = %q, want completed", got)
	}

	testutil.FailErr(t, "Finish failed turn during shutdown", h.svc.Finish(ctx, h.sess.ID, true, true, ""))
	if !h.svc.Pending(h.sess.ID) {
		t.Fatal("expected deferred interrupted settlement after failed Finish")
	}
	finishExec()

	testutil.FailErr(t, "Drain failed shutdown turn", h.svc.Drain(ctx, h.sess.ID))
	h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(ctx)

	if h.svc.Pending(h.sess.ID) {
		t.Fatal("expected no pending settlement after shutdown Drain")
	}
	if h.rt.CoordinatorLoop().Turns.Busy() {
		t.Fatal("expected async turn registry to be drained after shutdown")
	}
	finalSess, err := h.store.Sessions.Get(ctx, h.sess.ID)
	testutil.FailErr(t, "read session after shutdown", err)
	if finalSess.Status != api.SessionStatusIdle {
		t.Fatalf("session status after shutdown = %s, want idle", finalSess.Status)
	}
	assertSingleIdlePublication(t, h, api.SessionIdleDispositionInterrupted)
}
