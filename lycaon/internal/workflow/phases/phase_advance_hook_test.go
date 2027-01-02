package phases_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflow "github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/workflowtest"
	"github.com/lycaon/lycaon/pkg/api"
)

var (
	errEntryHookFailed  = errors.New("transient entry hook failure")
	errChildStartFailed = errors.New("transient start child failure")
)

type recordedPhaseWork struct {
	runID     string
	sessionID string
	phase     string
	entryID   int64
	nudge     bool
}

type childStartAttempt struct {
	parentID        string
	childWorkflowID string
}

func committedEntryID(t *testing.T, ctx context.Context, wfStore *runstate.Repository, run *api.WorkflowRun) int64 {
	t.Helper()
	vars, err := wfStore.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars for entry ID", err)
	return runstate.PhaseWakeFromVars(vars, run).EntryID
}

func drainPhaseAdvancedEvents(t *testing.T, ch <-chan api.EventEnvelope) []api.WorkflowEvent {
	t.Helper()
	var out []api.WorkflowEvent
	for {
		select {
		case env, ok := <-ch:
			if !ok {
				return out
			}
			if env.Topic != api.EventTopicWorkflow {
				continue
			}
			var ev api.WorkflowEvent
			testutil.FailErr(t, "unmarshal workflow event", json.Unmarshal(env.Data, &ev))
			if ev.Event == api.WorkflowEventKindPhaseAdvanced {
				out = append(out, ev)
			}
		default:
			return out
		}
	}
}

func TestTryAutoAdvanceInvokesPhaseAdvancedHook(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "auto-advance-hook.db")

	store := store.NewSQL(sqlDB)
	hookManifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:       "hook-test",
		Version:  "1.0.0",
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "stub", CompleteWhen: vocabulary.CompleteWhenGatesSatisfied, Gates: []string{"plan_stub_valid"}, Next: "done"},
			{ID: "done"},
		},
	})
	manifestReg := workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		workflowdef.ManifestKey(hookManifest.ID, hookManifest.Version): hookManifest,
	})
	hub := events.NewMemoryHub()
	wfStore := workflowpersistence.New(sqlDB)
	mgr := workflow.NewManager(wfStore, store, manifestReg, &events.Publisher{Hub: hub})
	dir := t.TempDir()
	workflowtest.WireBlueprintDeps(mgr, dir)

	ctx := context.Background()

	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	ch, unsub, err := hub.Subscribe(ctx, events.Subscription{Project: sess.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe hub", err)
	defer unsub()

	run, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{WorkflowID: "hook-test", WorkflowVersion: "1.0.0"})
	testutil.FailErr(t, "mgr.StartHuman failed", err)
	if run.CurrentPhase != "stub" {
		t.Fatalf("phase = %q want stub", run.CurrentPhase)
	}
	_ = drainPhaseAdvancedEvents(t, ch)

	var hooked *recordedPhaseWork
	mgr.Children.EnsurePhaseWork = func(_ context.Context, r *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if !req.NudgeCoordinator || r == nil {
			return workflow.WakeOutcomeHeld, nil
		}
		hooked = &recordedPhaseWork{
			runID:     r.ID,
			sessionID: r.SessionID,
			phase:     r.CurrentPhase,
			entryID:   req.EntryID,
			nudge:     req.NudgeCoordinator,
		}
		return workflow.WakeOutcomeWoken, nil
	}

	vars, err := wfStore.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "wfStore.Runs.GetScaffoldVars failed", err)
	vars = runstate.SetGateSatisfied(vars, "plan_stub_valid", true)
	if err := wfStore.State.UpdateVars(ctx, run, sess.WorkspacePath, vars); err != nil {
		testutil.FailErr(t, "wfStore.State.UpdateVars failed", err)
	}

	if _, err := mgr.Phases.TryAutoAdvance(ctx, run.ID); err != nil {
		testutil.FailErr(t, "mgr.Phases.TryAutoAdvance failed", err)
	}
	updated, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "mgr.Get failed", err)
	if updated.CurrentPhase != "done" {
		t.Fatalf("phase = %q", updated.CurrentPhase)
	}
	wantEntry := committedEntryID(t, ctx, wfStore, updated)
	if hooked == nil || hooked.runID != updated.ID || hooked.sessionID != sess.ID || hooked.phase != "done" || hooked.entryID != wantEntry {
		t.Fatalf("hooked = %+v, want run=%q session=%q phase=done entry=%d", hooked, updated.ID, sess.ID, wantEntry)
	}
	evs := drainPhaseAdvancedEvents(t, ch)
	if len(evs) != 1 || evs[0].WorkflowRunID != run.ID || evs[0].PreviousPhase != "stub" || evs[0].Phase != "done" {
		t.Fatalf("phase_advanced events = %+v, want 1 event (run=%q prev=stub phase=done)", evs, run.ID)
	}
}

type failOnceChildStarts struct {
	runstate.StartsRepository
	remaining atomic.Int32
	err       error

	mu       sync.Mutex
	attempts []childStartAttempt
}

func (f *failOnceChildStarts) StartChild(ctx context.Context, parent, child *api.WorkflowRun, mutation runstate.ChildStartMutation) error {
	f.mu.Lock()
	var parentID, childWF string
	if parent != nil {
		parentID = parent.ID
	}
	if child != nil {
		childWF = child.WorkflowID
	}
	f.attempts = append(f.attempts, childStartAttempt{parentID: parentID, childWorkflowID: childWF})
	f.mu.Unlock()
	if f.remaining.Add(-1) >= 0 {
		return f.err
	}
	return f.StartsRepository.StartChild(ctx, parent, child, mutation)
}

func (f *failOnceChildStarts) snapshotAttempts() []childStartAttempt {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]childStartAttempt, len(f.attempts))
	copy(out, f.attempts)
	return out
}

func (f *failOnceChildStarts) resetAttempts() {
	f.mu.Lock()
	f.attempts = nil
	f.mu.Unlock()
}

func newChildInvokeManifestFixture(t *testing.T, dbName string) (*workflow.RunManager, *runstate.Repository, *api.Session, *failOnceChildStarts, <-chan api.EventEnvelope) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, dbName)
	sessStore := store.NewSQL(sqlDB)
	childManifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:       "sub-work",
		Version:  "1.0.0",
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", CompleteWhen: vocabulary.CompleteWhenGatesSatisfied, Gates: []string{"plan_stub_valid"}, Next: "done"},
			{ID: "done", Terminal: true},
		},
	})
	parentManifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:       "parent-flow",
		Version:  "1.0.0",
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:           "plan",
				CompleteWhen: vocabulary.CompleteWhenGatesSatisfied,
				Gates:        []string{"plan_stub_valid"},
				Next:         "delegate",
				Transitions:  []workflowdef.PhaseTransitionDef{{ID: "go-delegate", To: "delegate", Actors: []string{string(workflowdef.TransitionActorHuman)}}},
			},
			{
				ID:             "delegate",
				CompleteWhen:   vocabulary.CompleteWhenGatesSatisfied,
				Gates:          []string{"child_run_complete"},
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{WorkflowID: "sub-work", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone},
				InvokeTrigger:  workflowdef.InvokeTriggerPhaseEnter,
				Next:           "done",
			},
			{ID: "done", Terminal: true},
		},
	})
	manifestReg := workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		workflowdef.ManifestKey(childManifest.ID, childManifest.Version):   childManifest,
		workflowdef.ManifestKey(parentManifest.ID, parentManifest.Version): parentManifest,
	})
	hub := events.NewMemoryHub()
	wfStore := workflowpersistence.New(sqlDB)
	mgr := workflow.NewManager(wfStore, sessStore, manifestReg, &events.Publisher{Hub: hub})
	dir := t.TempDir()
	workflowtest.WireBlueprintDeps(mgr, dir)
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)
	sess, err := sessStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	ch, unsub, err := hub.Subscribe(t.Context(), events.Subscription{Project: sess.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe hub", err)
	t.Cleanup(unsub)

	failStarts := &failOnceChildStarts{StartsRepository: mgr.Children.Starts, err: errChildStartFailed}
	mgr.Children.Starts = failStarts
	return mgr, wfStore, sess, failStarts, ch
}

func TestFireTransitionPublishesPhaseAdvancedWhenEntryStepsFail(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failHook  bool
		failChild bool
		wantErr   error
		denyErr   error
	}{
		{name: "phase_enter_hook_only", failHook: true, wantErr: errEntryHookFailed, denyErr: errChildStartFailed},
		{name: "invoke_child_only", failChild: true, wantErr: errChildStartFailed, denyErr: errEntryHookFailed},
		{name: "hook_and_child_both_fail", failHook: true, failChild: true, wantErr: errEntryHookFailed},
		{name: "ordinary_success"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			mgr, wfStore, sess, failStarts, ch := newChildInvokeManifestFixture(t, "fire-"+tc.name+".db")
			run, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{WorkflowID: "parent-flow", WorkflowVersion: "1.0.0"})
			testutil.FailErr(t, "StartHuman", err)
			_ = drainPhaseAdvancedEvents(t, ch)

			var (
				parentHookCalls int
				childHookCalls  int
				calls           []recordedPhaseWork
			)
			mgr.Children.EnsurePhaseWork = func(_ context.Context, r *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
				if r != nil {
					calls = append(calls, recordedPhaseWork{
						runID:     r.ID,
						sessionID: r.SessionID,
						phase:     r.CurrentPhase,
						entryID:   req.EntryID,
						nudge:     req.NudgeCoordinator,
					})
				}
				return workflow.WakeOutcomeHeld, nil
			}
			mgr.Phases.PhaseEnterHook = func(_ context.Context, rc *workflowphases.RunContext, _ workflowdef.PhaseDef) error {
				if rc != nil && rc.RunID == run.ID && rc.Phase == "delegate" {
					parentHookCalls++
					if tc.failHook {
						return errEntryHookFailed
					}
				} else if rc != nil && rc.WorkflowID == "sub-work" && rc.Phase == "work" {
					childHookCalls++
				}
				return nil
			}
			if tc.failChild {
				failStarts.remaining.Store(1)
			}

			_, err = mgr.Phases.FireTransition(ctx, run.ID, "go-delegate", workflowdef.TransitionActorHuman)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("FireTransition err = %v, want %v", err, tc.wantErr)
				}
				if tc.denyErr != nil && errors.Is(err, tc.denyErr) {
					t.Fatalf("FireTransition err = %v unexpectedly wrapped %v", err, tc.denyErr)
				}
			} else if err != nil {
				testutil.FailErr(t, "FireTransition ordinary_success", err)
			}

			if parentHookCalls != 1 {
				t.Fatalf("parent PhaseEnterHook calls = %d, want 1", parentHookCalls)
			}
			wantChildHooks := 1
			if tc.failChild {
				wantChildHooks = 0
			}
			if childHookCalls != wantChildHooks {
				t.Fatalf("child PhaseEnterHook calls = %d, want %d", childHookCalls, wantChildHooks)
			}
			attempts := failStarts.snapshotAttempts()
			if len(attempts) != 1 || attempts[0].parentID != run.ID || attempts[0].childWorkflowID != "sub-work" {
				t.Fatalf("StartChild attempts = %+v, want 1 attempt for (parent=%q child=sub-work)", attempts, run.ID)
			}

			// Verify actual phase_advanced publication on the configured event publisher.
			evs := drainPhaseAdvancedEvents(t, ch)
			if len(evs) != 1 || evs[0].WorkflowRunID != run.ID || evs[0].PreviousPhase != "plan" || evs[0].Phase != "delegate" {
				t.Fatalf("phase_advanced events = %+v, want 1 event (run=%q prev=plan phase=delegate)", evs, run.ID)
			}

			persisted, err := mgr.Store.Runs.Get(ctx, run.ID)
			testutil.FailErr(t, "Get persisted parent", err)
			parentEntry := committedEntryID(t, ctx, wfStore, persisted)

			if tc.failChild {
				if persisted.CurrentPhase != "delegate" || persisted.Status != api.WorkflowRunStatusRunning {
					t.Fatalf("persisted parent = (%q, %q), want (delegate, running)", persisted.CurrentPhase, persisted.Status)
				}
				var parentEnsured, parentNudged int
				for _, call := range calls {
					if call.runID == run.ID && call.phase == "delegate" {
						if call.sessionID != sess.ID || call.entryID != parentEntry {
							t.Fatalf("parent EnsurePhaseWork identity = %+v, want session=%q entry=%d", call, sess.ID, parentEntry)
						}
						parentEnsured++
						if call.nudge {
							parentNudged++
						}
					}
				}
				if parentEnsured != 1 || parentNudged != 0 {
					t.Fatalf("EnsurePhaseWork on failed child = (ensured=%d, nudged=%d), want (1, 0)", parentEnsured, parentNudged)
				}
			} else {
				if persisted.CurrentPhase != "delegate" || persisted.Status != api.WorkflowRunStatusPausedOnChild {
					t.Fatalf("persisted parent = (%q, %q), want (delegate, paused_on_child)", persisted.CurrentPhase, persisted.Status)
				}
				child, err := mgr.Store.Runs.LatestChildByParentRunID(ctx, run.ID)
				testutil.FailErr(t, "LatestChildByParentRunID", err)
				if child == nil || child.WorkflowID != "sub-work" || child.Status != api.WorkflowRunStatusRunning {
					t.Fatalf("child = %+v, want running sub-work", child)
				}
				childEntry := committedEntryID(t, ctx, wfStore, child)
				var childNudged int
				for _, call := range calls {
					if call.runID == run.ID && call.phase == "delegate" && call.nudge {
						t.Fatalf("parent spuriously nudged during child handoff: %+v", call)
					}
					if call.runID == child.ID && call.phase == "work" && call.nudge {
						if call.sessionID != sess.ID || call.entryID != childEntry {
							t.Fatalf("child EnsurePhaseWork identity = %+v, want session=%q entry=%d", call, sess.ID, childEntry)
						}
						childNudged++
					}
				}
				if childNudged != 1 {
					t.Fatalf("child nudges = %d, want 1 (calls=%+v)", childNudged, calls)
				}
			}
		})
	}
}

func TestFailedInvokeChildPublishesAndRecoversOnRetryAndRestart(t *testing.T) {
	ctx := t.Context()
	mgr, wfStore, sess, failStarts, ch := newChildInvokeManifestFixture(t, "invoke-retry.db")
	run, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{WorkflowID: "parent-flow", WorkflowVersion: "1.0.0"})
	testutil.FailErr(t, "StartHuman", err)
	_ = drainPhaseAdvancedEvents(t, ch)

	var calls []recordedPhaseWork
	mgr.Children.EnsurePhaseWork = func(_ context.Context, r *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if r != nil {
			calls = append(calls, recordedPhaseWork{
				runID:     r.ID,
				sessionID: r.SessionID,
				phase:     r.CurrentPhase,
				entryID:   req.EntryID,
				nudge:     req.NudgeCoordinator,
			})
		}
		return workflow.WakeOutcomeWoken, nil
	}
	failStarts.remaining.Store(1)

	vars, err := wfStore.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	vars = runstate.SetGateSatisfied(vars, "plan_stub_valid", true)
	testutil.FailErr(t, "UpdateVars", wfStore.State.UpdateVars(ctx, run, sess.WorkspacePath, vars))

	_, err = mgr.Phases.TryAutoAdvance(ctx, run.ID)
	if !errors.Is(err, errChildStartFailed) {
		t.Fatalf("first TryAutoAdvance err = %v, want %v", err, errChildStartFailed)
	}
	evs := drainPhaseAdvancedEvents(t, ch)
	if len(evs) != 1 || evs[0].WorkflowRunID != run.ID || evs[0].PreviousPhase != "plan" || evs[0].Phase != "delegate" {
		t.Fatalf("phase_advanced events after failed invoke = %+v, want 1 event (run=%q prev=plan phase=delegate)", evs, run.ID)
	}
	afterFail, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get run after failed invoke", err)
	if afterFail.CurrentPhase != "delegate" || afterFail.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("run after failed invoke = (%q, %q), want (delegate, running)", afterFail.CurrentPhase, afterFail.Status)
	}
	parentEntry := committedEntryID(t, ctx, wfStore, afterFail)
	var parentEnsured, parentNudged int
	for _, call := range calls {
		if call.runID == run.ID && call.phase == "delegate" {
			if call.sessionID != sess.ID || call.entryID != parentEntry {
				t.Fatalf("failed-advance parent callback = %+v, want session=%q entry=%d", call, sess.ID, parentEntry)
			}
			parentEnsured++
			if call.nudge {
				parentNudged++
			}
		}
	}
	if parentEnsured != 1 || parentNudged != 0 {
		t.Fatalf("EnsurePhaseWork on failed phase_enter child = (ensured=%d, parentNudged=%d), want (1, 0)", parentEnsured, parentNudged)
	}

	// Next TryAutoAdvance retries ReconcileRun and starts the child workflow.
	calls = nil
	retried, err := mgr.Phases.TryAutoAdvance(ctx, run.ID)
	testutil.FailErr(t, "retry TryAutoAdvance", err)
	if retried.Status != api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("retried parent status = %q, want paused_on_child", retried.Status)
	}
	child, err := mgr.Store.Runs.LatestChildByParentRunID(ctx, run.ID)
	testutil.FailErr(t, "LatestChildByParentRunID", err)
	if child == nil || child.WorkflowID != "sub-work" || child.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("child = %+v, want running sub-work", child)
	}
	childEntry := committedEntryID(t, ctx, wfStore, child)
	var retryParentNudged, retryChildNudged int
	for _, call := range calls {
		if call.runID == run.ID && call.nudge {
			retryParentNudged++
		}
		if call.runID == child.ID && call.phase == "work" && call.nudge {
			if call.sessionID != sess.ID || call.entryID != childEntry {
				t.Fatalf("child handoff callback = %+v, want session=%q entry=%d", call, sess.ID, childEntry)
			}
			retryChildNudged++
		}
	}
	if retryParentNudged != 0 || retryChildNudged != 1 {
		t.Fatalf("after child retry handoff nudges = (parent=%d, child=%d), want (0, 1)", retryParentNudged, retryChildNudged)
	}

	// Boot recovery also attempts and completes the pending phase_enter child for a running parent.
	mgr2, wfStore2, sess2, failStarts2, ch2 := newChildInvokeManifestFixture(t, "invoke-boot-recover.db")
	run2, err := mgr2.Starts.StartHuman(ctx, sess2.ID, api.StartWorkflowRunRequest{WorkflowID: "parent-flow", WorkflowVersion: "1.0.0"})
	testutil.FailErr(t, "StartHuman run2", err)
	_ = drainPhaseAdvancedEvents(t, ch2)
	failStarts2.remaining.Store(1)
	vars2, err := wfStore2.Runs.GetScaffoldVars(ctx, run2.ID)
	testutil.FailErr(t, "GetScaffoldVars run2", err)
	vars2 = runstate.SetGateSatisfied(vars2, "plan_stub_valid", true)
	testutil.FailErr(t, "UpdateVars run2", wfStore2.State.UpdateVars(ctx, run2, sess2.WorkspacePath, vars2))
	if _, err := mgr2.Phases.TryAutoAdvance(ctx, run2.ID); !errors.Is(err, errChildStartFailed) {
		t.Fatalf("run2 TryAutoAdvance err = %v, want %v", err, errChildStartFailed)
	}
	failStarts2.resetAttempts()
	testutil.FailErr(t, "RecoverOpenRuns", mgr2.Children.RecoverOpenRuns(ctx))
	recAttempts := failStarts2.snapshotAttempts()
	if len(recAttempts) != 1 || recAttempts[0].parentID != run2.ID || recAttempts[0].childWorkflowID != "sub-work" {
		t.Fatalf("RecoverOpenRuns StartChild attempts = %+v, want 1 attempt for (parent=%q child=sub-work)", recAttempts, run2.ID)
	}
	recovered, err := mgr2.Store.Runs.Get(ctx, run2.ID)
	testutil.FailErr(t, "Get recovered run2", err)
	if recovered.Status != api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("recovered run2 status = %q, want paused_on_child", recovered.Status)
	}
}

type recordingWakeSettlement struct {
	workflowphases.PhaseSettlement
	wakes []recordedPhaseWork
}

func (r *recordingWakeSettlement) WakePhase(ctx context.Context, run *api.WorkflowRun, entryID int64) error {
	if run != nil {
		r.wakes = append(r.wakes, recordedPhaseWork{
			runID:     run.ID,
			sessionID: run.SessionID,
			phase:     run.CurrentPhase,
			entryID:   entryID,
		})
	}
	return r.PhaseSettlement.WakePhase(ctx, run, entryID)
}

func TestFinishPhaseEntryThreadsUpdatedEntryIDAfterImmediateChild(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "immediate-child-entry.db")
	sessStore := store.NewSQL(sqlDB)
	immediateChild := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:       "instant-child",
		Version:  "1.0.0",
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "done", Terminal: true},
		},
	})
	parentManifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:       "parent-instant-child",
		Version:  "1.0.0",
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "plan", CompleteWhen: vocabulary.CompleteWhenGatesSatisfied, Gates: []string{"topology_report_delivered"}, Next: "delegate"},
			{
				ID:            "delegate",
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "instant-child",
					Version:    "1.0.0",
					Blueprint:  workflowdef.ChildBlueprintNone,
				},
				CompleteWhen: vocabulary.CompleteWhenGatesSatisfied,
				Gates:        []string{"child_run_complete"},
				Next:         "review",
			},
			{ID: "review", CompleteWhen: vocabulary.CompleteWhenGatesSatisfied, Gates: []string{"human_approval"}, Next: "done"},
			{ID: "done", Terminal: true},
		},
	})
	reg := workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		workflowdef.ManifestKey(parentManifest.ID, parentManifest.Version): parentManifest,
		workflowdef.ManifestKey(immediateChild.ID, immediateChild.Version): immediateChild,
	})
	hub := events.NewMemoryHub()
	wfStore := workflowpersistence.New(sqlDB)
	mgr := workflow.NewManager(wfStore, sessStore, reg, &events.Publisher{Hub: hub})
	condReg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{
		ChildRunStatus: func(ctx context.Context, childRunID string) (string, error) {
			child, err := wfStore.Runs.Get(ctx, childRunID)
			if errors.Is(err, runstate.ErrNotFound) || child == nil {
				return "", nil
			}
			if err != nil {
				return "", err
			}
			return string(child.Status), nil
		},
	})
	testutil.FailErr(t, "NewDefaultRegistry", err)
	mgr.SetConditionRegistry(condReg)
	dir := t.TempDir()
	workflowtest.WireBlueprintDeps(mgr, dir)

	ctx := t.Context()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)
	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create session", err)

	run, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID:      parentManifest.ID,
		WorkflowVersion: parentManifest.Version,
	})
	testutil.FailErr(t, "StartHuman", err)

	var delegateEntryID int64
	mgr.Phases.PhaseEnterHook = func(_ context.Context, rc *workflowphases.RunContext, _ workflowdef.PhaseDef) error {
		if rc.RunID == run.ID && rc.Phase == "delegate" {
			delegateEntryID = rc.EntryID
		}
		return nil
	}

	spy := &recordingWakeSettlement{PhaseSettlement: mgr.Phases.Settlement}
	mgr.Phases.Settlement = spy

	var ensured []recordedPhaseWork
	mgr.Children.EnsurePhaseWork = func(_ context.Context, active *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		ensured = append(ensured, recordedPhaseWork{
			runID:     active.ID,
			sessionID: active.SessionID,
			phase:     active.CurrentPhase,
			entryID:   req.EntryID,
			nudge:     req.NudgeCoordinator,
		})
		if req.NudgeCoordinator {
			return workflow.WakeOutcomeWoken, nil
		}
		return workflow.WakeOutcomeHeld, nil
	}

	vars, err := wfStore.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	vars = runstate.SatisfyGateInVars(vars, "topology_report_delivered")
	testutil.FailErr(t, "UpdateVars", wfStore.State.UpdateVars(ctx, run, sess.WorkspacePath, vars))

	after, returnedEntryID, err := mgr.Phases.TryAutoAdvanceWithEntry(ctx, run.ID)
	testutil.FailErr(t, "TryAutoAdvanceWithEntry", err)
	if after == nil || after.Status != api.WorkflowRunStatusRunning || after.CurrentPhase != "review" {
		t.Fatalf("after = %+v, want running in review", after)
	}
	reviewEntryID := committedEntryID(t, ctx, wfStore, after)
	if delegateEntryID <= 0 || reviewEntryID <= delegateEntryID {
		t.Fatalf("entry IDs: delegate=%d review=%d, want 0 < delegate < review", delegateEntryID, reviewEntryID)
	}
	if returnedEntryID != reviewEntryID {
		t.Fatalf("TryAutoAdvanceWithEntry returned entryID = %d, want %d (delegate was %d)", returnedEntryID, reviewEntryID, delegateEntryID)
	}
	if len(spy.wakes) == 0 {
		t.Fatal("expected WakePhase to be called for review")
	}
	lastWake := spy.wakes[len(spy.wakes)-1]
	if lastWake.phase != "review" || lastWake.entryID != reviewEntryID {
		t.Fatalf("WakePhase called with %+v, want phase=review entryID=%d", lastWake, reviewEntryID)
	}
	reviewNudges := 0
	for _, call := range ensured {
		if call.runID == run.ID && call.phase == "review" && call.nudge {
			if call.entryID != reviewEntryID {
				t.Fatalf("review wake entryID = %d, want %d", call.entryID, reviewEntryID)
			}
			reviewNudges++
		}
	}
	if reviewNudges != 1 {
		t.Fatalf("review nudges = %d, want 1", reviewNudges)
	}
}
