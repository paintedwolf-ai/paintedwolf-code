package turnsettlement

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/usernotice"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubQuiescenceWorkflow struct{}

func (stubQuiescenceWorkflow) ActiveBySession(context.Context, string) (*api.WorkflowRun, error) {
	return &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning}, nil
}
func (stubQuiescenceWorkflow) GetScaffoldVars(context.Context, string) (map[string]any, error) {
	return nil, nil
}
func (stubQuiescenceWorkflow) HumanApprovalAwaiting(context.Context, string) (bool, error) {
	return false, nil
}
func (stubQuiescenceWorkflow) HostObligationHeld(context.Context, string) (bool, error) {
	return false, nil
}
func (stubQuiescenceWorkflow) HostObligationHoldKinds(context.Context, string) []string { return nil }

type quiescenceHarness struct {
	store       *store.Repositories
	sess        *api.Session
	hub         *events.MemoryHub
	eventCh     <-chan api.EventEnvelope
	promptMutex *promptstate.MutexRegistry
	rt          *coordinator.Runtime
	svc         *Service
	onQuiesce   *func(context.Context, string)
	deps        *loopwake.LoopDeps
}

func newQuiescenceHarness(
	t *testing.T,
	prog progress.Snapshot,
	actionable func(context.Context, loopwake.HostWakeActionableInput) (api.WakeReason, error),
	runPrompt func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error),
) *quiescenceHarness {
	t.Helper()
	ctx := t.Context()
	projectID := uuid.NewString()
	st := storetest.New(t, projectID)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, projectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark session busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))

	hub := events.NewMemoryHub()
	eventCh, unsub, err := hub.Subscribe(ctx, events.Subscription{Project: sess.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe events", err)
	t.Cleanup(unsub)

	status := execution.NewStatus(st.Sessions, st.Transcript)
	status.SetPublisher(&events.Publisher{Hub: hub})
	promptMutex := &promptstate.MutexRegistry{}
	var (
		svc       *Service
		onQuiesce func(context.Context, string)
	)
	deps := loopwake.LoopDeps{
		GetSession: func(gCtx context.Context, sessionID string) (*api.Session, error) {
			return st.Sessions.Get(gCtx, sessionID)
		},
		ParentWorkerReading: func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{Known: true}, nil
		},
		Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		WorkflowSource: &loopwake.WorkflowDomains{
			Runs:        stubQuiescenceWorkflow{},
			Approvals:   stubQuiescenceWorkflow{},
			Obligations: stubQuiescenceWorkflow{},
		},
		IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
		HostWakeActionable:   actionable,
		RunPrompt:            runPrompt,
		LoopProcessDeps: loopwake.LoopProcessDeps{
			OnLoopQuiescent: func(qCtx context.Context, sessionID string) {
				if onQuiesce != nil {
					onQuiesce(qCtx, sessionID)
				}
				_ = svc.SettlePending(qCtx, sessionID)
			},
		},
	}
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps { return deps },
	})
	svc = New(st.Sessions, stubGate{}, promptMutex, status, nil, &batchcontrol.Service{})
	testutil.FailErr(t, "bind stock notices", svc.SetNotices(usernotice.NewCatalog(stockNotices(t))))
	svc.SetRuntime(rt)
	svc.SetProgress(stubProgressReader{snap: prog})
	_ = rt.CoordinatorLoop()

	return &quiescenceHarness{
		store:       st,
		sess:        sess,
		hub:         hub,
		eventCh:     eventCh,
		promptMutex: promptMutex,
		rt:          rt,
		svc:         svc,
		onQuiesce:   &onQuiesce,
		deps:        &deps,
	}
}

func collectIdleDispositions(t *testing.T, ch <-chan api.EventEnvelope) []api.SessionIdleDisposition {
	t.Helper()
	var out []api.SessionIdleDisposition
	for _, ev := range collectIdleEvents(t, ch) {
		out = append(out, ev.IdleDisposition)
	}
	return out
}

func collectIdleEvents(t *testing.T, ch <-chan api.EventEnvelope) []api.SessionEvent {
	t.Helper()
	var out []api.SessionEvent
	for {
		select {
		case env := <-ch:
			raw, err := json.Marshal(env.Data)
			testutil.FailErr(t, "marshal event data", err)
			var ev api.SessionEvent
			if err := json.Unmarshal(raw, &ev); err != nil {
				continue
			}
			if ev.Status == api.SessionStatusIdle {
				out = append(out, ev)
			}
		default:
			return out
		}
	}
}

type mutableProgressReader struct {
	mu   sync.Mutex
	snap progress.Snapshot
}

func (r *mutableProgressReader) Snapshot(context.Context, string) (progress.Snapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snap, nil
}

func (r *mutableProgressReader) Set(snap progress.Snapshot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.snap = snap
}

type hookWorkflowReports struct {
	onDeliver func(context.Context, string, string)
}

func (h hookWorkflowReports) MaybeDeliverTopologyReport(ctx context.Context, sessionID, closeoutID string) error {
	if h.onDeliver != nil {
		h.onDeliver(ctx, sessionID, closeoutID)
	}
	return nil
}

type noopWorkflowPolicy struct{}

func (noopWorkflowPolicy) AssertSessionCompletion(context.Context, string) error { return nil }
func (noopWorkflowPolicy) CurrentPhase(context.Context, string) (string, error)  { return "", nil }

func TestQuiescenceSettlement_StaleWakeDropsAfterDeferredRegistration(t *testing.T) {
	ctx := t.Context()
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

	finishExec := h.rt.CoordinatorLoop().Admission.BeginPromptExecution(ctx, h.sess.ID)
	h.svc.Begin(h.sess.ID)
	_ = h.rt.CoordinatorLoop().Nudges.Nudge(ctx, h.sess.ID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	if !h.rt.CoordinatorLoop().Nudges.HasPendingLoopWakes(h.sess.ID) {
		t.Fatal("expected pending loop wake while turn active")
	}

	testutil.FailErr(t, "finish turn with pending stale wake", h.svc.Finish(ctx, h.sess.ID, false, true, ""))
	if !h.svc.Pending(h.sess.ID) {
		t.Fatal("expected deferred quiescence settlement to be retained after Finish")
	}
	if got := collectIdleDispositions(t, h.eventCh); len(got) != 0 {
		t.Fatalf("unexpected premature idle events before releasing execution: %v", got)
	}
	finishExec()
	if !h.svc.Pending(h.sess.ID) {
		t.Fatal("expected deferred quiescence settlement to remain pending before Drain")
	}
	if got := collectIdleDispositions(t, h.eventCh); len(got) != 0 {
		t.Fatalf("unexpected premature idle events before drain: %v", got)
	}

	testutil.FailErr(t, "drain stale wake", h.svc.Drain(ctx, h.sess.ID))
	h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(ctx)

	updated, err := h.store.Sessions.Get(ctx, h.sess.ID)
	testutil.FailErr(t, "read session after drain", err)
	if updated.Status != api.SessionStatusIdle {
		t.Fatalf("session status = %s, want idle", updated.Status)
	}
	if promptCalls.Load() != 0 {
		t.Fatalf("RunPrompt calls = %d, want 0", promptCalls.Load())
	}
	disps := collectIdleDispositions(t, h.eventCh)
	if len(disps) != 1 || disps[0] != api.SessionIdleDispositionCompleted {
		t.Fatalf("idle dispositions = %v, want [completed]", disps)
	}
	if rec, ok := h.rt.CoordinatorLoop().Waits.ActiveSleepRecord(h.sess.ID); !ok || rec.Kind != loopwake.SleepHoldIdleAfterHost {
		t.Fatalf("expected idle-after-host sleep record after quiescence settlement, got ok=%t rec=%+v", ok, rec)
	}
}

func TestQuiescenceSettlement_StaleWakeDropsWhilePromptLockHeldBeforeDrain(t *testing.T) {
	ctx := t.Context()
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

	// Hold the session prompt lock across Finish and an early DrainLoopPending
	// so OnLoopQuiescent fires while SettlePending's TryLock cannot acquire it.
	lock := h.promptMutex.Acquire(h.sess.ID)
	lock.Lock()

	finishExec := h.rt.CoordinatorLoop().Admission.BeginPromptExecution(ctx, h.sess.ID)
	h.svc.Begin(h.sess.ID)
	_ = h.rt.CoordinatorLoop().Nudges.Nudge(ctx, h.sess.ID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	testutil.FailErr(t, "finish turn under prompt lock", h.svc.Finish(ctx, h.sess.ID, false, true, ""))
	finishExec()

	// Stale wake drains and notifies quiescence while prompt lock is still held.
	h.rt.DrainLoopPending(ctx, h.sess.ID)
	h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(ctx)
	if h.rt.CoordinatorLoop().Nudges.HasPendingLoopWakes(h.sess.ID) {
		t.Fatal("expected stale wake to be drained")
	}
	stillBusy, err := h.store.Sessions.Get(ctx, h.sess.ID)
	testutil.FailErr(t, "read session while lock held", err)
	if stillBusy.Status != api.SessionStatusBusy {
		t.Fatalf("session settled while prompt lock held: %s", stillBusy.Status)
	}
	if !h.svc.Pending(h.sess.ID) {
		t.Fatal("expected deferred quiescence entry to survive contended OnLoopQuiescent")
	}

	lock.Unlock()
	testutil.FailErr(t, "post-unlock Drain settles deferred quiescence entry", h.svc.Drain(ctx, h.sess.ID))
	h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(ctx)

	updated, err := h.store.Sessions.Get(ctx, h.sess.ID)
	testutil.FailErr(t, "read session after post-unlock drain", err)
	if updated.Status != api.SessionStatusIdle {
		t.Fatalf("session status = %s, want idle", updated.Status)
	}
	if promptCalls.Load() != 0 {
		t.Fatalf("RunPrompt calls = %d, want 0", promptCalls.Load())
	}
	disps := collectIdleDispositions(t, h.eventCh)
	if len(disps) != 1 || disps[0] != api.SessionIdleDispositionCompleted {
		t.Fatalf("idle dispositions = %v, want [completed]", disps)
	}
}

func TestQuiescenceSettlement_StaleWakeDropsAfterClassificationBeforeRegistration(t *testing.T) {
	ctx := t.Context()
	var promptCalls atomic.Int32
	var quiescentSawNoEntry atomic.Bool
	doneSnap := progress.NewSnapshot("run-1", progress.Row{ID: "p1", Label: "done", State: progress.ProgressStateDone})
	var h *quiescenceHarness
	var finishExec func()
	h = newQuiescenceHarness(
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
	*h.onQuiesce = func(_ context.Context, sessionID string) {
		if !h.svc.Pending(sessionID) {
			quiescentSawNoEntry.Store(true)
		}
	}
	h.svc.SetWorkflow(&WorkflowDomains{
		Phases: stubWorkflowPhases{},
		Policy: noopWorkflowPolicy{},
		Reports: hookWorkflowReports{
			onDeliver: func(dCtx context.Context, sessionID, _ string) {
				// Runs after OnTurnComplete classified UserTurnSettleOnQuiescence and before putEntry.
				finishExec()
				h.rt.DrainLoopPending(dCtx, sessionID)
				h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(dCtx)
			},
		},
	})

	finishExec = h.rt.CoordinatorLoop().Admission.BeginPromptExecution(ctx, h.sess.ID)
	h.svc.Begin(h.sess.ID)
	_ = h.rt.CoordinatorLoop().Nudges.Nudge(ctx, h.sess.ID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	if !h.rt.CoordinatorLoop().Nudges.HasPendingLoopWakes(h.sess.ID) {
		t.Fatal("expected pending loop wake before Finish")
	}
	testutil.FailErr(t, "finish with stale wake dropping before registration", h.svc.Finish(ctx, h.sess.ID, false, true, ""))

	if !quiescentSawNoEntry.Load() {
		t.Fatal("expected OnLoopQuiescent to run before putEntry and observe no deferred entry")
	}
	if !h.svc.Pending(h.sess.ID) {
		t.Fatal("expected Finish to register deferred quiescence entry after early drop")
	}
	stillBusy, err := h.store.Sessions.Get(ctx, h.sess.ID)
	testutil.FailErr(t, "read session before post-unlock drain", err)
	if stillBusy.Status != api.SessionStatusBusy {
		t.Fatalf("session status before Drain = %s, want busy", stillBusy.Status)
	}

	// Normal post-unlock Drain (matching turnadmission/queue_prompt.go) settles exactly once.
	testutil.FailErr(t, "post-unlock Drain", h.svc.Drain(ctx, h.sess.ID))
	h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(ctx)

	updated, err := h.store.Sessions.Get(ctx, h.sess.ID)
	testutil.FailErr(t, "read session after Drain", err)
	if updated.Status != api.SessionStatusIdle {
		t.Fatalf("session status = %s, want idle", updated.Status)
	}
	if promptCalls.Load() != 0 {
		t.Fatalf("RunPrompt calls = %d, want 0", promptCalls.Load())
	}
	disps := collectIdleDispositions(t, h.eventCh)
	if len(disps) != 1 || disps[0] != api.SessionIdleDispositionCompleted {
		t.Fatalf("idle dispositions = %v, want [completed]", disps)
	}
}

func TestQuiescenceSettlement_RealSuccessorTakesOwnershipWithoutPrematureIdle(t *testing.T) {
	ctx := t.Context()
	var promptCalls atomic.Int32
	doneSnap := progress.NewSnapshot("run-1", progress.Row{ID: "p1", Label: "done", State: progress.ProgressStateDone})
	var h *quiescenceHarness
	h = newQuiescenceHarness(
		t,
		doneSnap,
		func(context.Context, loopwake.HostWakeActionableInput) (api.WakeReason, error) {
			return "", nil
		},
		func(runCtx context.Context, _ loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			promptCalls.Add(1)
			// Successor turn begins, parks on an explicit wait, and finishes with UserTurnContinues.
			endSuccessor := h.rt.CoordinatorLoop().Admission.BeginPromptExecution(runCtx, h.sess.ID)
			h.svc.Begin(h.sess.ID)
			h.rt.CoordinatorLoop().Waits.EnterSleep(
				runCtx,
				h.sess.ID,
				time.Now().Add(time.Hour),
				"successor wait",
				[]loopwake.WaitTrigger{loopwake.WaitTriggerTimer},
				nil,
				loopwake.SleepMoverHost,
				loopwake.SleepHoldExplicitWait,
			)
			h.rt.CoordinatorLoop().Waits.MarkWaitCalled(h.sess.ID)
			testutil.FailErr(t, "finish parked successor turn", h.svc.Finish(runCtx, h.sess.ID, false, true, ""))
			endSuccessor()
			return &promptresult.Result{}, nil
		},
	)

	finishExec := h.rt.CoordinatorLoop().Admission.BeginPromptExecution(ctx, h.sess.ID)
	h.svc.Begin(h.sess.ID)
	_ = h.rt.CoordinatorLoop().Nudges.Nudge(ctx, h.sess.ID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	if !h.rt.CoordinatorLoop().Nudges.HasPendingLoopWakes(h.sess.ID) {
		t.Fatal("expected pending loop wake before Finish")
	}
	testutil.FailErr(t, "finish first turn with real wake", h.svc.Finish(ctx, h.sess.ID, false, true, ""))
	finishExec()
	testutil.FailErr(t, "drain real successor wake", h.svc.Drain(ctx, h.sess.ID))
	h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(ctx)

	if promptCalls.Load() != 1 {
		t.Fatalf("RunPrompt calls = %d, want 1", promptCalls.Load())
	}
	if rec, ok := h.rt.CoordinatorLoop().Waits.ActiveSleepRecord(h.sess.ID); !ok || rec.DecisionReason != "successor wait" {
		t.Fatalf("expected successor to own active wait after drain, got ok=%t rec=%+v", ok, rec)
	}
	stillBusy, err := h.store.Sessions.Get(ctx, h.sess.ID)
	testutil.FailErr(t, "read session after parked successor", err)
	if stillBusy.Status != api.SessionStatusBusy {
		t.Fatalf("session status = %s, want busy while successor wait is armed", stillBusy.Status)
	}
	if h.svc.Pending(h.sess.ID) {
		t.Fatal("expected successor Begin/Finish(UserTurnContinues) to clear predecessor deferred entry")
	}
	if got := collectIdleDispositions(t, h.eventCh); len(got) != 0 {
		t.Fatalf("unexpected premature idle events while successor owns turn: %v", got)
	}
}

func TestQuiescenceSettlement_ChangedEligibilityBeforeDrainPreventsPrematureIdle(t *testing.T) {
	ctx := t.Context()
	doneSnap := progress.NewSnapshot("run-1", progress.Row{ID: "p1", Label: "done", State: progress.ProgressStateDone})
	prog := &mutableProgressReader{snap: doneSnap}
	var h *quiescenceHarness
	h = newQuiescenceHarness(
		t,
		doneSnap,
		func(context.Context, loopwake.HostWakeActionableInput) (api.WakeReason, error) {
			return api.WakeReasonNonActionable, nil
		},
		func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			h.svc.Begin(h.sess.ID)
			return &promptresult.Result{}, nil
		},
	)
	h.svc.SetProgress(prog)

	finishExec := h.rt.CoordinatorLoop().Admission.BeginPromptExecution(ctx, h.sess.ID)
	h.svc.Begin(h.sess.ID)
	_ = h.rt.CoordinatorLoop().Nudges.Nudge(ctx, h.sess.ID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	testutil.FailErr(t, "finish turn eligible except pending wake", h.svc.Finish(ctx, h.sess.ID, false, true, ""))
	if !h.svc.Pending(h.sess.ID) {
		t.Fatal("expected deferred quiescence entry after classification")
	}

	// Eligibility changes before drain: a required progress row opens.
	prog.Set(progress.NewSnapshot("run-1",
		progress.Row{ID: "p1", Label: "done", State: progress.ProgressStateDone},
		progress.Row{ID: "p2", Label: "newly opened work", State: progress.ProgressStatePending},
	))

	finishExec()
	testutil.FailErr(t, "drain after eligibility changed", h.svc.Drain(ctx, h.sess.ID))
	h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(ctx)

	stillBusy, err := h.store.Sessions.Get(ctx, h.sess.ID)
	testutil.FailErr(t, "read session after changed eligibility", err)
	if stillBusy.Status != api.SessionStatusBusy {
		t.Fatalf("session status = %s, want busy after eligibility changed", stillBusy.Status)
	}
	if h.svc.Pending(h.sess.ID) {
		t.Fatal("successor did not take ownership")
	}
	if got := collectIdleDispositions(t, h.eventCh); len(got) != 0 {
		t.Fatalf("unexpected premature idle events after eligibility changed: %v", got)
	}
}

func TestQuiescenceSettlement_LiveObligationWithPendingWakeNeverSettlesIdle(t *testing.T) {
	for _, tc := range []struct {
		name    string
		unknown bool
	}{
		{"open progress", false},
		{"unreadable progress at finish", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			openSnap := progress.NewSnapshot("run-1",
				progress.Row{ID: "p1", Label: "done", State: progress.ProgressStateDone},
				progress.Row{ID: "p2", Label: "still open", State: progress.ProgressStatePending},
			)
			var h *quiescenceHarness
			var successors atomic.Int32
			h = newQuiescenceHarness(
				t,
				openSnap,
				func(context.Context, loopwake.HostWakeActionableInput) (api.WakeReason, error) {
					return api.WakeReasonNonActionable, nil
				},
				func(_ context.Context, in loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
					if in.Wake != anchor.LoopWake {
						t.Errorf("unexpected successor wake: %s", in.Wake)
					}
					successors.Add(1)
					h.svc.Begin(h.sess.ID)
					return &promptresult.Result{}, nil
				},
			)

			var reads atomic.Int32
			h.svc.SetProgress(hookProgressReader{onSnapshot: func(context.Context, string) (progress.Snapshot, error) {
				if reads.Add(1) == 1 && tc.unknown {
					return progress.Snapshot{}, errors.New("progress unavailable")
				}
				return openSnap, nil
			}})
			finishExec := h.rt.CoordinatorLoop().Admission.BeginPromptExecution(ctx, h.sess.ID)
			h.svc.Begin(h.sess.ID)
			_ = h.rt.CoordinatorLoop().Nudges.Nudge(ctx, h.sess.ID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
			testutil.FailErr(t, "finish turn with open progress and pending wake", h.svc.Finish(ctx, h.sess.ID, false, true, ""))
			if !h.svc.Pending(h.sess.ID) {
				t.Fatal("the queued wake has not yet transferred ownership")
			}
			finishExec()

			testutil.FailErr(t, "drain stale wake with open progress", h.svc.Drain(ctx, h.sess.ID))
			h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(ctx)

			if reads.Load() < 2 || successors.Load() != 1 || h.svc.Pending(h.sess.ID) {
				t.Fatalf("reads=%d successors=%d pending=%t", reads.Load(), successors.Load(), h.svc.Pending(h.sess.ID))
			}
			stillBusy, err := h.store.Sessions.Get(ctx, h.sess.ID)
			testutil.FailErr(t, "read session after drain with open progress", err)
			if stillBusy.Status != api.SessionStatusBusy {
				t.Fatalf("session status = %s, want busy when live obligation remains", stillBusy.Status)
			}
			if got := collectIdleDispositions(t, h.eventCh); len(got) != 0 {
				t.Fatalf("unexpected idle events while live obligation remains: %v", got)
			}
		})
	}
}

type hookProgressReader struct {
	onSnapshot func(context.Context, string) (progress.Snapshot, error)
}

func (r hookProgressReader) Snapshot(ctx context.Context, rootID string) (progress.Snapshot, error) {
	return r.onSnapshot(ctx, rootID)
}

func TestQuiescenceSettlement_ContendedOnLoopQuiescentDuringSettlePendingHandoff(t *testing.T) {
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

	// 1. Control: genuinely pending wake with no contending OnLoopQuiescent exits in 1 pass without spinning.
	finishExec := h.rt.CoordinatorLoop().Admission.BeginPromptExecution(ctx, h.sess.ID)
	h.svc.Begin(h.sess.ID)
	_ = h.rt.CoordinatorLoop().Nudges.Nudge(ctx, h.sess.ID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	testutil.FailErr(t, "finish turn with pending wake", h.svc.Finish(ctx, h.sess.ID, false, true, ""))

	var snapshotCalls atomic.Int32
	h.svc.SetProgress(hookProgressReader{
		onSnapshot: func(context.Context, string) (progress.Snapshot, error) {
			snapshotCalls.Add(1)
			return doneSnap, nil
		},
	})
	testutil.FailErr(t, "unclaimed SettlePending while wake genuinely pending", h.svc.SettlePending(ctx, h.sess.ID))
	if snapshotCalls.Load() != 0 {
		t.Fatalf("expected immediate exit on unclaimed BeginUserTurnSettlement, snapshotCalls=%d", snapshotCalls.Load())
	}
	if !h.svc.Pending(h.sess.ID) {
		t.Fatal("expected deferred entry to remain pending while wake genuinely pending")
	}

	// 2. Overlap: hold the prompt lock while running the production locked pass
	// (settlePendingLocked) which observes the pending wake (!claimed -> restores
	// entry -> keepChecking=true). Then clear the wake and invoke a contending
	// SettlePending while the lock is STILL held (strictly after observing pending!).
	// Finally unlock and run the post-unlock retry pass via SettlePending, verifying
	// live registered-lock exclusion from INSIDE the retry pass.
	lock := h.promptMutex.Acquire(h.sess.ID)
	lock.Lock()
	finishExec()
	h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(ctx)

	preSess, err := h.store.Sessions.Get(ctx, h.sess.ID)
	testutil.FailErr(t, "read session before overlap", err)
	if preSess.Status != api.SessionStatusBusy || !h.svc.Pending(h.sess.ID) {
		lock.Unlock()
		t.Fatalf("pre-overlap invariant failed: status=%s pending=%t, want busy and pending=true", preSess.Status, h.svc.Pending(h.sess.ID))
	}

	// Re-queue a pending wake under held execution so pass 1 observes !claimed.
	endPending := h.rt.CoordinatorLoop().Admission.BeginPromptExecution(ctx, h.sess.ID)
	_ = h.rt.CoordinatorLoop().Nudges.Nudge(ctx, h.sess.ID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	err1, keepChecking := h.svc.settlePendingLocked(ctx, h.sess.ID)
	testutil.FailErr(t, "locked pass 1 observing pending wake", err1)
	if !keepChecking || !h.svc.Pending(h.sess.ID) {
		endPending()
		lock.Unlock()
		t.Fatalf("expected locked pass 1 to restore entry with keepChecking=true, got keepChecking=%t pending=%t", keepChecking, h.svc.Pending(h.sess.ID))
	}

	// Strictly AFTER pass 1 observed pending and while lock is STILL held:
	// let endPending() release execution so the real async drain drops the stale
	// PhaseAdvanced wake and invokes the real OnLoopQuiescent -> SettlePending
	// callback against the held prompt lock.
	quiesceContended := make(chan struct{}, 1)
	*h.onQuiesce = func(context.Context, string) {
		select {
		case quiesceContended <- struct{}{}:
		default:
		}
	}
	endPending()
	select {
	case <-quiesceContended:
	case <-time.After(3 * time.Second):
		lock.Unlock()
		t.Fatal("real OnLoopQuiescent callback did not contend while prompt lock was held")
	}
	h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(ctx)

	// Install hook to verify live registered-lock exclusion from INSIDE the retry pass.
	var retryPassRan atomic.Int32
	var registeredLockExcluded atomic.Bool
	h.svc.SetProgress(hookProgressReader{
		onSnapshot: func(context.Context, string) (progress.Snapshot, error) {
			retryPassRan.Add(1)
			probe := h.promptMutex.Acquire(h.sess.ID)
			if probe.TryLock() {
				probe.Unlock()
			} else {
				registeredLockExcluded.Store(true)
			}
			return doneSnap, nil
		},
	})

	// Release pass 1's lock and invoke production's exact post-unlock handoff boundary.
	lock.Unlock()
	testutil.FailErr(t, "production post-unlock handoff", h.svc.settlePendingAfterUnlock(ctx, h.sess.ID, err1, keepChecking))
	h.rt.CoordinatorLoop().Turns.WaitForAsyncTurns(ctx)

	if got := retryPassRan.Load(); got != 1 {
		t.Fatalf("retry pass Snapshot calls = %d, want 1", got)
	}
	if !registeredLockExcluded.Load() {
		t.Fatal("retry pass did not hold a live registered prompt lock")
	}

	updated, err := h.store.Sessions.Get(ctx, h.sess.ID)
	testutil.FailErr(t, "read session after contended handoff", err)
	if updated.Status != api.SessionStatusIdle {
		t.Fatalf("session status = %s, want idle (single SettlePending handoff)", updated.Status)
	}
	disps := collectIdleDispositions(t, h.eventCh)
	if len(disps) != 1 || disps[0] != api.SessionIdleDispositionCompleted {
		t.Fatalf("idle dispositions = %v, want [completed]", disps)
	}
}

type completedNoActiveRunWorkflow struct {
	stubQuiescenceWorkflow
}

func (completedNoActiveRunWorkflow) ActiveBySession(context.Context, string) (*api.WorkflowRun, error) {
	return nil, nil
}

func TestQuiescenceSettlement_CompletedWorkflowWithArmedLeaseDoesNotSpin(t *testing.T) {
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

	// Wire loopWorkflowSource returning no active run so completedWorkflow returns
	// completed=true, and wire a real awaitstore with an unrelated armed durable lease
	// so CloseCompletedWorkflowWait returns (false, nil) while workers are idle.
	h.svc.SetWorkflowSource(&loopwake.WorkflowDomains{
		Runs:        completedNoActiveRunWorkflow{},
		Approvals:   completedNoActiveRunWorkflow{},
		Obligations: completedNoActiveRunWorkflow{},
	})
	awaitDB := &awaitstore.Store{DB: h.store.DB()}
	h.rt.CoordinatorLoop().Subscriptions.SetWaitStore(awaitDB)
	deadline := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	armedLease, err := awaitDB.Arm(ctx, awaitstore.Lease{
		SessionID:  h.sess.ID,
		ProjectID:  h.sess.ProjectID,
		ProfileID:  "coordinator",
		Deadline:   deadline,
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"cmd-1"}}},
		Reason:     "unrelated process wait",
	})
	testutil.FailErr(t, "arm durable wait lease", err)
	h.svc.deferredWorkflowCompletions.Store(h.sess.ID, "completed-run-1")

	done := make(chan error, 1)
	go func() {
		done <- h.svc.SettlePending(ctx, h.sess.ID)
	}()

	select {
	case err := <-done:
		testutil.FailErr(t, "SettlePending with completed workflow and armed lease", err)
	case <-time.After(2 * time.Second):
		t.Fatal("SettlePending spun indefinitely on CloseCompletedWorkflowWait returning (false, nil)")
	}

	stillBusy, err := h.store.Sessions.Get(ctx, h.sess.ID)
	testutil.FailErr(t, "read session after non-ready workflow wait", err)
	if stillBusy.Status != api.SessionStatusBusy {
		t.Fatalf("session status = %s, want busy while unrelated lease is armed", stillBusy.Status)
	}
	if _, stillDeferred := h.svc.deferredWorkflowCompletions.Load(h.sess.ID); !stillDeferred {
		t.Fatal("expected deferredWorkflowCompletions to remain preserved (confirming non-ready CloseCompletedWorkflowWait branch)")
	}
	gotLease, found, err := awaitDB.ForSession(ctx, h.sess.ID)
	testutil.FailErr(t, "read preserved durable wait lease", err)
	if !found || gotLease.ID != armedLease.ID || !gotLease.Deadline.Equal(armedLease.Deadline) {
		t.Fatalf("preserved durable lease = (found=%t id=%q deadline=%v), want id=%q deadline=%v",
			found, gotLease.ID, gotLease.Deadline, armedLease.ID, armedLease.Deadline)
	}
}
