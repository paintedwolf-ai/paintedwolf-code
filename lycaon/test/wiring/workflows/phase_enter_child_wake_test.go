package workflows

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/vocabulary"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

var errChildWorkflowStartupFailed = errors.New("child workflow startup failed")

type childStartAttempt struct {
	parentID        string
	childWorkflowID string
}

type failChildStartsOnce struct {
	runstate.StartsRepository
	remaining atomic.Int32
	err       error

	mu       sync.Mutex
	attempts []childStartAttempt
}

func (f *failChildStartsOnce) StartChild(ctx context.Context, parent, child *api.WorkflowRun, mutation runstate.ChildStartMutation) error {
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

func (f *failChildStartsOnce) snapshotAttempts() []childStartAttempt {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]childStartAttempt, len(f.attempts))
	copy(out, f.attempts)
	return out
}

func (f *failChildStartsOnce) resetAttempts() {
	f.mu.Lock()
	f.attempts = nil
	f.mu.Unlock()
}

type phaseWorkCall struct {
	runID     string
	sessionID string
	phase     string
	entryID   int64
	nudge     bool
}

type childWakeHarness struct {
	h          *wiring.Harness
	limits     *toggleLoopLimits
	ctx        context.Context
	sess       *api.Session
	dir        string
	failStarts *failChildStartsOnce

	mu    sync.Mutex
	calls []phaseWorkCall
}

func newChildWakeHarness(t *testing.T, name string) *childWakeHarness {
	t.Helper()
	childManifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:       "child-flow",
		Version:  "1.0.0",
		Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Question: "What should the child do?"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", OnEnter: workflowdef.PhaseOnEnter{PromptCoordinator: true}, CompleteWhen: vocabulary.CompleteWhenGatesSatisfied, Gates: []string{"plan_stub_valid"}, Next: "done"},
			{ID: "done", Terminal: true},
		},
	})
	parentManifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "parent-flow",
		Version: "1.0.0",
		Request: &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Question: "What should we work on?"},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:      "plan",
				OnEnter: workflowdef.PhaseOnEnter{PromptCoordinator: true},
				Next:    "delegate",
				Transitions: []workflowdef.PhaseTransitionDef{
					{ID: "go-delegate", To: "delegate", Actors: []string{workflowdef.TransitionActorHuman, workflowdef.TransitionActorCoordinator}},
					{ID: "go-ordinary", To: "ordinary", Actors: []string{workflowdef.TransitionActorHuman, workflowdef.TransitionActorCoordinator}},
				},
			},
			{
				ID:             "delegate",
				OnEnter:        workflowdef.PhaseOnEnter{PromptCoordinator: true},
				CompleteWhen:   vocabulary.CompleteWhenGatesSatisfied,
				Gates:          []string{"child_run_complete"},
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{WorkflowID: "child-flow", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone},
				InvokeTrigger:  workflowdef.InvokeTriggerPhaseEnter,
				Next:           "done",
			},
			{
				ID:           "ordinary",
				OnEnter:      workflowdef.PhaseOnEnter{PromptCoordinator: true},
				CompleteWhen: vocabulary.CompleteWhenGatesSatisfied,
				Gates:        []string{"plan_stub_valid"},
				Next:         "done",
			},
			{ID: "done", Terminal: true},
		},
	})
	h := wiring.BuildForTest(t,
		wiring.WithManifestRegistry(map[string]workflowdef.Manifest{
			workflowdef.ManifestKey(childManifest.ID, childManifest.Version):   childManifest,
			workflowdef.ManifestKey(parentManifest.ID, parentManifest.Version): parentManifest,
		}),
		wiring.WithRecordingLLM(),
	)
	limits := &toggleLoopLimits{}
	limits.enabled.Store(true)
	h.Sessions.Manager.Limits.SetProvider(limits)

	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, name)
	projectID := uuid.NewString()
	h.AttachProjectRoot(t, projectID, dir)
	sess, err := h.Store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureSpec, ProjectID: projectID}, projectID)
	testutil.FailErr(t, "create session", err)

	failStarts := &failChildStartsOnce{
		StartsRepository: h.Workflows.Manager.Children.Starts,
		err:              errChildWorkflowStartupFailed,
	}
	h.Workflows.Manager.Children.Starts = failStarts

	cwh := &childWakeHarness{
		h:          h,
		limits:     limits,
		ctx:        ctx,
		sess:       sess,
		dir:        dir,
		failStarts: failStarts,
	}
	origEnsure := h.Workflows.Manager.Children.EnsurePhaseWork
	h.Workflows.Manager.Children.EnsurePhaseWork = func(callCtx context.Context, run *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if run != nil {
			cwh.mu.Lock()
			cwh.calls = append(cwh.calls, phaseWorkCall{
				runID:     run.ID,
				sessionID: run.SessionID,
				phase:     run.CurrentPhase,
				entryID:   req.EntryID,
				nudge:     req.NudgeCoordinator,
			})
			cwh.mu.Unlock()
		}
		return origEnsure(callCtx, run, req)
	}
	return cwh
}

func (c *childWakeHarness) committedEntryID(t *testing.T, run *api.WorkflowRun) int64 {
	t.Helper()
	vars, err := c.h.Workflows.Manager.Store.Runs.GetScaffoldVars(c.ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars for entry ID", err)
	rec, ok := runstate.CommittedPhaseWakeFromVars(vars, run)
	if !ok || rec.EntryID <= 0 {
		t.Fatalf("run %s phase %q missing stored phase_wake record in scaffold vars: %+v", run.ID, run.CurrentPhase, vars["phase_wake"])
	}
	return rec.EntryID
}

func (c *childWakeHarness) awaitRequest(t *testing.T, index int) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := c.h.Recording.AwaitRequest(waitCtx, index)
	testutil.FailErr(t, "await model request", err)
}

func (c *childWakeHarness) startAndSettleInitial(t *testing.T) *api.WorkflowRun {
	t.Helper()
	run, err := c.h.Workflows.Manager.Starts.StartHuman(c.ctx, c.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID:      "parent-flow",
		WorkflowVersion: "1.0.0",
		Request:         "verify phase_enter child wake delivery",
	})
	testutil.FailErr(t, "StartHuman parent-flow", err)
	if run.CurrentPhase != "plan" || run.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("initial run = (%q, %q), want (plan, running)", run.CurrentPhase, run.Status)
	}
	c.awaitRequest(t, 0)
	c.h.Sessions.Manager.Coordinator.WaitForTurns(c.ctx)
	c.resetCalls()
	c.failStarts.resetAttempts()
	reloaded, err := c.h.Workflows.Manager.Store.Runs.Get(c.ctx, run.ID)
	testutil.FailErr(t, "reload settled run", err)
	return reloaded
}

func (c *childWakeHarness) resetCalls() {
	c.mu.Lock()
	c.calls = nil
	c.mu.Unlock()
}

func (c *childWakeHarness) snapshotCalls() []phaseWorkCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]phaseWorkCall, len(c.calls))
	copy(out, c.calls)
	return out
}

func (c *childWakeHarness) wakeSnapshot() []actionoutcome.WakeRecord {
	all := c.h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(c.sess.ID).Wakes.Snapshot()
	slices.SortFunc(all, func(a, b actionoutcome.WakeRecord) int {
		switch {
		case a.Sequence < b.Sequence:
			return -1
		case a.Sequence > b.Sequence:
			return 1
		default:
			return 0
		}
	})
	return all
}

type wakeKey struct {
	sessionID string
	sequence  uint64
}

func (c *childWakeHarness) seenWakes() map[wakeKey]bool {
	seen := map[wakeKey]bool{}
	for _, w := range c.wakeSnapshot() {
		seen[wakeKey{sessionID: w.SessionID, sequence: w.Sequence}] = true
	}
	return seen
}

func (c *childWakeHarness) newWakesSince(before map[wakeKey]bool) []actionoutcome.WakeRecord {
	var out []actionoutcome.WakeRecord
	for _, w := range c.wakeSnapshot() {
		if !before[wakeKey{sessionID: w.SessionID, sequence: w.Sequence}] {
			out = append(out, w)
		}
	}
	return out
}

func (c *childWakeHarness) assertSingleAssociatedWake(t *testing.T, wakesBefore map[wakeKey]bool, wantRunID, wantPhase string, wantEntryID int64) {
	t.Helper()
	newWakes := c.newWakesSince(wakesBefore)
	if len(newWakes) != 1 {
		t.Fatalf("new wakes after drain = %d (%+v), want 1", len(newWakes), newWakes)
	}
	w := newWakes[0]
	if w.SessionID != c.sess.ID || w.TurnID == "" || w.PhaseEntryPrompt == nil {
		t.Fatalf("wake record = %+v, want session=%q non-empty turn_id and phase_entry_prompt", w, c.sess.ID)
	}
	if w.PhaseEntryPrompt.RunID != wantRunID || w.PhaseEntryPrompt.PhaseID != wantPhase || w.PhaseEntryPrompt.EntryID != wantEntryID {
		t.Fatalf("wake target = %+v, want (run=%q phase=%q entry=%d)", w.PhaseEntryPrompt, wantRunID, wantPhase, wantEntryID)
	}
}

func (c *childWakeHarness) requestCount() int {
	return len(c.h.Recording.AllRequests())
}

func TestPhaseEnterChildWakeFailedStartupSuppressesParentWake(t *testing.T) {
	t.Run("advance", func(t *testing.T) {
		c := newChildWakeHarness(t, "child-wake-advance-fail")
		run := c.startAndSettleInitial(t)
		wakesBefore := c.seenWakes()
		reqsBefore := c.requestCount()

		c.failStarts.remaining.Store(10)
		if _, err := c.h.Workflows.Manager.Phases.Advance(c.ctx, run.ID); !errors.Is(err, errChildWorkflowStartupFailed) {
			t.Fatalf("Advance err = %v, want %v", err, errChildWorkflowStartupFailed)
		}
		c.h.Sessions.Manager.Coordinator.WaitForTurns(c.ctx)

		attempts := c.failStarts.snapshotAttempts()
		if len(attempts) != 1 || attempts[0].parentID != run.ID || attempts[0].childWorkflowID != "child-flow" {
			t.Fatalf("StartChild attempts on failed advance = %+v, want 1 attempt for (parent=%q child=child-flow)", attempts, run.ID)
		}
		after, err := c.h.Workflows.Manager.Store.Runs.Get(c.ctx, run.ID)
		testutil.FailErr(t, "reload parent after failed advance", err)
		if after.CurrentPhase != "delegate" || after.Status != api.WorkflowRunStatusRunning {
			t.Fatalf("parent after failed advance = (%q, %q), want (delegate, running)", after.CurrentPhase, after.Status)
		}
		if got := c.newWakesSince(wakesBefore); len(got) != 0 {
			t.Fatalf("parent wakes after failed child advance = %+v, want no new parent wake", got)
		}
		if got := c.requestCount(); got != reqsBefore {
			t.Fatalf("model requests after failed child advance = %d (before %d), want no model request", got, reqsBefore)
		}
		wantEntry := c.committedEntryID(t, after)
		var ensuredWithoutNudge bool
		for _, call := range c.snapshotCalls() {
			if call.runID == run.ID && call.phase == "delegate" {
				if call.nudge {
					t.Fatalf("EnsurePhaseWork nudged parent on failed phase_enter child advance: %+v", call)
				}
				if call.sessionID != c.sess.ID || call.entryID != wantEntry {
					t.Fatalf("EnsurePhaseWork identity = %+v, want session=%q entry=%d", call, c.sess.ID, wantEntry)
				}
				ensuredWithoutNudge = true
			}
		}
		if !ensuredWithoutNudge {
			t.Fatalf("expected EnsurePhaseWork to run without nudge for topology/obligation work, got %+v", c.snapshotCalls())
		}
	})

	t.Run("transition", func(t *testing.T) {
		c := newChildWakeHarness(t, "child-wake-transition-fail")
		run := c.startAndSettleInitial(t)
		wakesBefore := c.seenWakes()
		reqsBefore := c.requestCount()

		c.failStarts.remaining.Store(10)
		if _, err := c.h.Workflows.Manager.Phases.FireTransition(c.ctx, run.ID, "go-delegate", workflowdef.TransitionActorHuman); !errors.Is(err, errChildWorkflowStartupFailed) {
			t.Fatalf("FireTransition err = %v, want %v", err, errChildWorkflowStartupFailed)
		}
		c.h.Sessions.Manager.Coordinator.WaitForTurns(c.ctx)

		attempts := c.failStarts.snapshotAttempts()
		if len(attempts) != 1 || attempts[0].parentID != run.ID || attempts[0].childWorkflowID != "child-flow" {
			t.Fatalf("StartChild attempts on failed transition = %+v, want 1 attempt for (parent=%q child=child-flow)", attempts, run.ID)
		}
		after, err := c.h.Workflows.Manager.Store.Runs.Get(c.ctx, run.ID)
		testutil.FailErr(t, "reload parent after failed transition", err)
		if after.CurrentPhase != "delegate" || after.Status != api.WorkflowRunStatusRunning {
			t.Fatalf("parent after failed transition = (%q, %q), want (delegate, running)", after.CurrentPhase, after.Status)
		}
		if got := c.newWakesSince(wakesBefore); len(got) != 0 {
			t.Fatalf("parent wakes after failed child transition = %+v, want no new parent wake", got)
		}
		if got := c.requestCount(); got != reqsBefore {
			t.Fatalf("model requests after failed child transition = %d (before %d), want no model request", got, reqsBefore)
		}
		wantEntry := c.committedEntryID(t, after)
		var ensuredWithoutNudge bool
		for _, call := range c.snapshotCalls() {
			if call.runID == run.ID && call.phase == "delegate" {
				if call.nudge {
					t.Fatalf("EnsurePhaseWork nudged parent on failed phase_enter child transition: %+v", call)
				}
				if call.sessionID != c.sess.ID || call.entryID != wantEntry {
					t.Fatalf("EnsurePhaseWork identity = %+v, want session=%q entry=%d", call, c.sess.ID, wantEntry)
				}
				ensuredWithoutNudge = true
			}
		}
		if !ensuredWithoutNudge {
			t.Fatalf("expected EnsurePhaseWork to run without nudge for topology/obligation work, got %+v", c.snapshotCalls())
		}
	})

	t.Run("recovery", func(t *testing.T) {
		c := newChildWakeHarness(t, "child-wake-recovery-fail")
		run := c.startAndSettleInitial(t)

		// Enter delegate with failed child start, then fail again during startup recovery.
		c.failStarts.remaining.Store(10)
		if _, err := c.h.Workflows.Manager.Phases.Advance(c.ctx, run.ID); !errors.Is(err, errChildWorkflowStartupFailed) {
			t.Fatalf("Advance err = %v, want %v", err, errChildWorkflowStartupFailed)
		}
		c.h.Sessions.Manager.Coordinator.WaitForTurns(c.ctx)
		wakesBefore := c.seenWakes()
		reqsBefore := c.requestCount()
		c.resetCalls()
		c.failStarts.resetAttempts()

		testutil.FailErr(t, "RecoverOpenRuns", c.h.Workflows.Manager.Children.RecoverOpenRuns(c.ctx))
		c.h.Sessions.Manager.Coordinator.WaitForTurns(c.ctx)

		recAttempts := c.failStarts.snapshotAttempts()
		if len(recAttempts) == 0 {
			t.Fatal("RecoverOpenRuns held parent without attempting StartChild for child-flow")
		}
		for _, att := range recAttempts {
			if att.parentID != run.ID || att.childWorkflowID != "child-flow" {
				t.Fatalf("unexpected RecoverOpenRuns StartChild attempt %+v, want (parent=%q child=child-flow)", att, run.ID)
			}
		}
		recovered, err := c.h.Workflows.Manager.Store.Runs.Get(c.ctx, run.ID)
		testutil.FailErr(t, "reload parent after failed recovery", err)
		if recovered.Status != api.WorkflowRunStatusPaused || recovered.PauseReason != workflow.PauseReasonRecoveryHeld {
			t.Fatalf("parent after failed recovery = (%q, %q), want (paused, %q)", recovered.Status, recovered.PauseReason, workflow.PauseReasonRecoveryHeld)
		}
		if got := c.newWakesSince(wakesBefore); len(got) != 0 {
			t.Fatalf("parent wakes after failed child recovery = %+v, want no new parent wake", got)
		}
		if got := c.requestCount(); got != reqsBefore {
			t.Fatalf("model requests after failed child recovery = %d (before %d), want no model request", got, reqsBefore)
		}
	})
}

func TestPhaseEnterChildWakeSuccessfulHandoffWakesChildOnly(t *testing.T) {
	c := newChildWakeHarness(t, "child-wake-handoff-ok")
	run := c.startAndSettleInitial(t)
	wakesBefore := c.seenWakes()
	reqsBefore := c.requestCount()

	advanced, err := c.h.Workflows.Manager.Phases.Advance(c.ctx, run.ID)
	testutil.FailErr(t, "Advance into phase_enter child", err)
	if advanced.Status != api.WorkflowRunStatusPausedOnChild || advanced.CurrentPhase != "delegate" {
		t.Fatalf("parent after child handoff = (%q, %q), want (paused_on_child, delegate)", advanced.Status, advanced.CurrentPhase)
	}
	child, err := c.h.Workflows.Manager.Store.Runs.LatestChildByParentRunID(c.ctx, run.ID)
	testutil.FailErr(t, "LatestChildByParentRunID", err)
	if child == nil || child.WorkflowID != "child-flow" || child.Status != api.WorkflowRunStatusRunning || child.SessionID != c.sess.ID {
		t.Fatalf("child = %+v, want running child-flow in session %q", child, c.sess.ID)
	}
	childEntry := c.committedEntryID(t, child)

	c.awaitRequest(t, reqsBefore)
	c.h.Sessions.Manager.Coordinator.WaitForTurns(c.ctx)

	if got := c.requestCount(); got != reqsBefore+1 {
		t.Fatalf("model requests after child handoff = %d, want %d", got, reqsBefore+1)
	}
	c.assertSingleAssociatedWake(t, wakesBefore, child.ID, "work", childEntry)

	var childNudges int
	for _, call := range c.snapshotCalls() {
		if call.runID == run.ID && call.phase == "delegate" && call.nudge {
			t.Fatalf("parent was spuriously nudged during child handoff: %+v", call)
		}
		if call.runID == child.ID && call.phase == "work" && call.nudge {
			if call.sessionID != c.sess.ID || call.entryID != childEntry {
				t.Fatalf("child EnsurePhaseWork identity = %+v, want session=%q entry=%d", call, c.sess.ID, childEntry)
			}
			childNudges++
		}
	}
	if childNudges != 1 {
		t.Fatalf("child workflow nudges = %d, want 1 (calls=%+v)", childNudges, c.snapshotCalls())
	}
}

func TestPhaseEnterChildWakePreservesOrdinaryAndLegacyDelivery(t *testing.T) {
	t.Run("ordinary_owed_delivery", func(t *testing.T) {
		c := newChildWakeHarness(t, "child-wake-ordinary")
		run := c.startAndSettleInitial(t)
		wakesBefore := c.seenWakes()
		reqsBefore := c.requestCount()

		next, err := c.h.Workflows.Manager.Phases.FireTransition(c.ctx, run.ID, "go-ordinary", workflowdef.TransitionActorHuman)
		testutil.FailErr(t, "FireTransition go-ordinary", err)
		if next.CurrentPhase != "ordinary" || next.Status != api.WorkflowRunStatusRunning {
			t.Fatalf("run after go-ordinary = (%q, %q), want (ordinary, running)", next.CurrentPhase, next.Status)
		}
		ordinaryEntry := c.committedEntryID(t, next)

		c.awaitRequest(t, reqsBefore)
		c.h.Sessions.Manager.Coordinator.WaitForTurns(c.ctx)

		if got := c.requestCount(); got != reqsBefore+1 {
			t.Fatalf("model requests after ordinary transition = %d, want %d", got, reqsBefore+1)
		}
		c.assertSingleAssociatedWake(t, wakesBefore, run.ID, "ordinary", ordinaryEntry)
	})

	t.Run("legacy_row_without_phase_wake", func(t *testing.T) {
		c := newChildWakeHarness(t, "child-wake-legacy")
		// Start with the coordinator loop off so no turn settles, then remove
		// phase_wake to model a legacy running row predating phase_wake.
		c.limits.enabled.Store(false)
		run, err := c.h.Workflows.Manager.Starts.StartHuman(c.ctx, c.sess.ID, api.StartWorkflowRunRequest{
			WorkflowID:      "parent-flow",
			WorkflowVersion: "1.0.0",
			Request:         "legacy request",
		})
		testutil.FailErr(t, "StartHuman legacy", err)
		vars, err := c.h.Workflows.Manager.Store.Runs.GetScaffoldVars(c.ctx, run.ID)
		testutil.FailErr(t, "GetScaffoldVars legacy", err)
		delete(vars, "phase_wake")
		testutil.FailErr(t, "UpdateVars legacy", c.h.Workflows.Manager.Store.State.UpdateVars(c.ctx, run, c.dir, vars))
		legacyRun, err := c.h.Workflows.Manager.Store.Runs.Get(c.ctx, run.ID)
		testutil.FailErr(t, "reload legacy run", err)

		c.limits.enabled.Store(true)
		c.resetCalls()
		wakesBefore := c.seenWakes()
		reqsBefore := c.requestCount()
		testutil.FailErr(t, "WakePhase legacy", c.h.Workflows.Manager.Children.WakePhase(c.ctx, legacyRun, legacyRun.Revision))

		c.awaitRequest(t, reqsBefore)
		c.h.Sessions.Manager.Coordinator.WaitForTurns(c.ctx)

		if got := c.requestCount(); got != reqsBefore+1 {
			t.Fatalf("model requests after legacy WakePhase = %d, want %d", got, reqsBefore+1)
		}
		newWakes := c.newWakesSince(wakesBefore)
		if len(newWakes) != 1 {
			t.Fatalf("new wakes after legacy WakePhase = %d (%+v), want 1", len(newWakes), newWakes)
		}
		w := newWakes[0]
		if w.SessionID != c.sess.ID || w.Anchor != string(anchor.PhaseAdvanced) || w.State != api.WakeStateDelivered || w.TurnID == "" || w.PhaseEntryPrompt != nil {
			t.Fatalf("legacy wake record = %+v, want delivered phase.advanced resume wake without phase_entry_prompt for session %q", w, c.sess.ID)
		}
		var legacyNudges int
		for _, call := range c.snapshotCalls() {
			if call.runID == legacyRun.ID && call.phase == "plan" && call.nudge {
				if call.sessionID != c.sess.ID || call.entryID != legacyRun.Revision {
					t.Fatalf("legacy EnsurePhaseWork identity = %+v, want session=%q entry=%d", call, c.sess.ID, legacyRun.Revision)
				}
				legacyNudges++
			}
		}
		if legacyNudges != 1 {
			t.Fatalf("legacy workflow nudges = %d, want 1 (calls=%+v)", legacyNudges, c.snapshotCalls())
		}
	})
}
