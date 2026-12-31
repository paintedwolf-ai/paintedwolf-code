package phases_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCoordinatorAndHostCannotAdvancePausedRun(t *testing.T) {
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "pause-actor-check", Version: "1.0.0",
		Phases: []string{"work", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", CompleteWhen: "var_truthy:ready", AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator},
			{ID: "done", Terminal: true},
		},
	})
	h := newTransitionHarness(t, manifest)
	route := transitionRoute{manifest: manifest, phase: manifest.PhaseDefs[0], target: "done"}
	run := h.start(t, route)
	run.Status = api.WorkflowRunStatusPaused
	testutil.FailErr(t, "pause run", runstatetest.Save(t.Context(), h.mgr.Store, run))
	paused, _ := h.stored(t, run.ID)

	for _, req := range []workflowphases.TransitionRequest{
		{Actor: workflowdef.TransitionActorCoordinator},
		{Actor: workflowphases.TransitionActorHost},
		{Actor: workflowphases.TransitionActorHost, Automatic: true},
	} {
		eval := h.mgr.Phases.EvaluateTransition(t.Context(), paused, req)
		requireEvaluation(t, eval, []workflowphases.TransitionReason{workflowphases.ReasonNotRunnable})
	}

	reg := registerAdvanceToolTestRegistry(t, h.mgr)
	tctx := toolContext("coordinator", paused.SessionID, h.dir)
	tctx.Identity.ToolCallID = "tc-paused"
	_, toolErr := reg.Run(t.Context(), "workflow_advance", map[string]any{}, tctx)
	var notRunnable *runstate.NotRunnableError
	if !errors.As(toolErr, &notRunnable) {
		t.Fatalf("coordinator workflow_advance on paused run err = %v, want NotRunnableError", toolErr)
	}
	stillPaused, _ := h.stored(t, run.ID)
	if stillPaused.CurrentPhase != "work" || stillPaused.Status != api.WorkflowRunStatusPaused {
		t.Fatalf("paused run moved after coordinator advance: %+v", stillPaused)
	}

	// A person may still advance a paused run.
	advanced, err := h.mgr.Phases.Advance(t.Context(), run.ID)
	testutil.FailErr(t, "human advance paused run", err)
	if advanced.CurrentPhase != "done" || advanced.Status != api.WorkflowRunStatusComplete {
		t.Fatalf("human advance paused run = %+v, want done/complete", advanced)
	}
}

type pauseBeforeNextReadRuns struct {
	runstate.RunsRepository
	mu     sync.Mutex
	armed  bool
	paused bool
	pause  func()
}

func (r *pauseBeforeNextReadRuns) Get(ctx context.Context, id string) (*api.WorkflowRun, error) {
	r.mu.Lock()
	doPause := r.armed && !r.paused
	if doPause {
		r.paused = true
	}
	r.mu.Unlock()
	if doPause {
		r.pause()
	}
	return r.RunsRepository.Get(ctx, id)
}

func TestPauseBetweenTopologyStageSettleAndAdvanceHoldsRun(t *testing.T) {
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "topo-pause-race", Version: "1.0.0",
		Phases: []string{"build", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:                 "build",
				BindTopologyStage:  "implement",
				CompleteWhen:       "var_truthy:ready",
				AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
			},
			{ID: "done", Terminal: true},
		},
	})
	h := newTransitionHarness(t, manifest)
	route := transitionRoute{manifest: manifest, phase: manifest.PhaseDefs[0], target: "done"}
	run := h.start(t, route)

	// Arm a pause that fires right after RecordTopologyStages stamps the
	// stage and before its host advance reads the run under the lock.
	baseRuns := h.mgr.Phases.Runs
	hooked := &pauseBeforeNextReadRuns{
		RunsRepository: baseRuns,
		pause: func() {
			stored, getErr := baseRuns.Get(t.Context(), run.ID)
			testutil.FailErr(t, "read run before pause", getErr)
			stored.Status = api.WorkflowRunStatusPaused
			testutil.FailErr(t, "pause between settle and advance", runstatetest.Save(t.Context(), h.mgr.Store, stored))
		},
	}
	h.mgr.Phases.Runs = hooked
	hooked.armed = true

	testutil.FailErr(t, "RecordTopologyStages", h.mgr.Phases.RecordTopologyStages(t.Context(), run.ID, map[string]string{"implement": "done"}, seedStageWorkers(t, h.mgr, run.ID, "implement"), ""))
	_, err := h.mgr.Phases.TryAutoAdvance(t.Context(), run.ID)
	testutil.FailErr(t, "TryAutoAdvance", err)
	after, _ := h.stored(t, run.ID)
	if after.Status != api.WorkflowRunStatusPaused || after.CurrentPhase != "build" {
		t.Fatalf("paused run advanced after topology settle: phase=%s status=%s", after.CurrentPhase, after.Status)
	}
}

func TestPhaseChangeBetweenTopologyStageSettleAndAdvanceHoldsNewPhase(t *testing.T) {
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "topo-phase-move-race", Version: "1.0.0",
		Phases: []string{"build", "review", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:                 "build",
				Next:               "review",
				BindTopologyStage:  "implement",
				CompleteWhen:       "var_truthy:ready",
				AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
			},
			{
				ID:                 "review",
				Next:               "done",
				CompleteWhen:       "var_truthy:ready",
				AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
			},
			{ID: "done", Terminal: true},
		},
	})
	h := newTransitionHarness(t, manifest)
	route := transitionRoute{manifest: manifest, phase: manifest.PhaseDefs[0], target: "review"}
	run := h.start(t, route)

	// Move the run to another coordinator-gated phase right before tryAutoAdvanceOne
	// reads the run under the lock; the settled stage of build must not advance review.
	baseRuns := h.mgr.Phases.Runs
	hooked := &pauseBeforeNextReadRuns{
		RunsRepository: baseRuns,
		pause: func() {
			stored, getErr := baseRuns.Get(t.Context(), run.ID)
			testutil.FailErr(t, "read run before phase move", getErr)
			stored.CurrentPhase = "review"
			testutil.FailErr(t, "move run to review before locked read", runstatetest.Save(t.Context(), h.mgr.Store, stored))
		},
	}
	h.mgr.Phases.Runs = hooked
	hooked.armed = true

	testutil.FailErr(t, "RecordTopologyStages", h.mgr.Phases.RecordTopologyStages(t.Context(), run.ID, map[string]string{"implement": "done"}, seedStageWorkers(t, h.mgr, run.ID, "implement"), ""))
	_, err := h.mgr.Phases.TryAutoAdvance(t.Context(), run.ID)
	testutil.FailErr(t, "TryAutoAdvance", err)
	after, _ := h.stored(t, run.ID)
	if after.Status != api.WorkflowRunStatusRunning || after.CurrentPhase != "review" {
		t.Fatalf("new coordinator phase advanced by earlier topology stage: phase=%s status=%s", after.CurrentPhase, after.Status)
	}
}

func TestChoiceEntryConditionClearsTargetProofsAndSkipsLeavingGates(t *testing.T) {
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "choice-entry-proofs", Version: "1.0.0",
		Phases: []string{"work", "review", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:           "work",
				CompleteWhen: "var_truthy:work_done",
				Transitions: []workflowdef.PhaseTransitionDef{
					{ID: "to_review", To: "review", Actors: []string{workflowdef.TransitionActorHuman}},
				},
			},
			{
				ID:        "review",
				Gates:     []string{"review_passed"},
				EntryWhen: "gate_satisfied:review_passed",
			},
			{ID: "done", Terminal: true},
		},
	})
	mgr, _, _, _ := testManagerWithRegistry(t)
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		workflowdef.ManifestKey(manifest.ID, manifest.Version): manifest,
	})
	ctx := t.Context()
	run, err := startRun(ctx, mgr, "sess-1", manifest.ID, manifest.Version)
	testutil.FailErr(t, "start run", err)
	// Satisfy target's own gate before the choice: clearChoiceEntryProofs must
	// clear it before evaluating target's entry_when, while work_done stays unmet.
	_, err = mgr.Phases.Vars.Stamp(ctx, run.ID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		return runstate.SetGateSatisfied(vars, "review_passed", true), true, nil
	})
	testutil.FailErr(t, "seed review_passed", err)

	_, err = mgr.Phases.FireTransition(ctx, run.ID, "to_review", workflowdef.TransitionActorHuman)
	var unmet *runstate.PhaseGateUnmetError
	if !errors.As(err, &unmet) {
		t.Fatalf("FireTransition with cleared target proof err = %v, want PhaseGateUnmetError", err)
	}
	after, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get run", err)
	if after.CurrentPhase != "work" {
		t.Fatalf("phase = %s, want work after unmet choice entry_when", after.CurrentPhase)
	}
}

func TestGateReadFailureReportedRegardlessOfGateOrder(t *testing.T) {
	const (
		unmetLeaf  = "var_truthy:gate_unmet"
		failedLeaf = "var_truthy:gate_failed"
	)
	for _, tc := range []struct {
		name string
		expr string
	}{
		{"unmet_then_unreadable", unmetLeaf + " and " + failedLeaf},
		{"unreadable_then_unmet", failedLeaf + " and " + unmetLeaf},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
				ID: "gate-order-" + tc.name, Version: "1.0.0",
				Phases: []string{"work", "done"},
				PhaseDefs: []workflowdef.PhaseDef{
					{ID: "work", CompleteWhen: tc.expr, AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto},
					{ID: "done", Terminal: true},
				},
			})
			h := newTransitionHarness(t, manifest)
			route := transitionRoute{manifest: manifest, phase: manifest.PhaseDefs[0], target: "done", auto: true}
			run := h.start(t, route)
			h.leaves.unmet = map[string]bool{unmetLeaf: true}
			h.leaves.failed = map[string]error{failedLeaf: errInjectedRead}

			eval := h.mgr.Phases.EvaluateTransition(t.Context(), run, workflowphases.TransitionRequest{
				Actor: workflowphases.TransitionActorHost, Automatic: true,
			})
			var sawUnmet, sawFailed bool
			for _, check := range eval.Checks {
				if check.Subject == unmetLeaf && check.Reason == workflowphases.ReasonGateUnmet && check.State == workflowphases.CheckOpen {
					sawUnmet = true
				}
				if check.Subject == failedLeaf && check.Reason == workflowphases.ReasonEvaluationFailed && check.State == workflowphases.CheckUnknown {
					sawFailed = true
				}
			}
			if !sawUnmet || !sawFailed {
				t.Fatalf("single checks lost their own results: %+v", eval.Checks)
			}

			// Host auto-advance must report the read failure in both orders.
			if _, autoErr := h.mgr.Phases.TryAutoAdvance(t.Context(), run.ID); !errors.Is(autoErr, errInjectedRead) {
				t.Fatalf("TryAutoAdvance err = %v, want %v", autoErr, errInjectedRead)
			}

			// Manual advance by hand must also report the read failure in both orders.
			if _, manualErr := h.mgr.Phases.Advance(t.Context(), run.ID); !errors.Is(manualErr, errInjectedRead) {
				t.Fatalf("Advance err = %v, want %v", manualErr, errInjectedRead)
			}
		})
	}
}

func TestRecordTopologyStagesPropagatesReadErrorAndRetriesViaTryAutoAdvance(t *testing.T) {
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "topo-read-err-retry", Version: "1.0.0",
		Phases: []string{"build", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:                 "build",
				BindTopologyStage:  "implement",
				CompleteWhen:       "var_truthy:ready",
				AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
			},
			{ID: "done", Terminal: true},
		},
	})
	h := newTransitionHarness(t, manifest)
	route := transitionRoute{manifest: manifest, phase: manifest.PhaseDefs[0], target: "done"}
	run := h.start(t, route)
	h.leaves.failed = map[string]error{"var_truthy:ready": errInjectedRead}

	testutil.FailErr(t, "RecordTopologyStages", h.mgr.Phases.RecordTopologyStages(t.Context(), run.ID, map[string]string{"implement": "stage-out"}, seedStageWorkers(t, h.mgr, run.ID, "implement"), ""))
	_, err := h.mgr.Phases.TryAutoAdvance(t.Context(), run.ID)
	if !errors.Is(err, errInjectedRead) {
		t.Fatalf("TryAutoAdvance err = %v, want %v", err, errInjectedRead)
	}
	afterErr, varsAfterErr := h.stored(t, run.ID)
	if afterErr.CurrentPhase != "build" || !runstate.TopologyStageComplete(varsAfterErr, "implement") {
		t.Fatalf("after read error: phase=%s stageComplete=%v, want build/true", afterErr.CurrentPhase, runstate.TopologyStageComplete(varsAfterErr, "implement"))
	}

	h.leaves.failed = nil
	advanced, retryErr := h.mgr.Phases.TryAutoAdvance(t.Context(), run.ID)
	testutil.FailErr(t, "TryAutoAdvance after read recovers", retryErr)
	if advanced.CurrentPhase != "done" || advanced.Status != api.WorkflowRunStatusComplete {
		t.Fatalf("after ordinary TryAutoAdvance: phase=%s status=%s, want done/complete", advanced.CurrentPhase, advanced.Status)
	}
}

func TestRecordTopologyStagesHoldsOnUnmetEntryWithoutError(t *testing.T) {
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "topo-unmet-entry", Version: "1.0.0",
		Phases: []string{"build", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:                 "build",
				BindTopologyStage:  "implement",
				CompleteWhen:       "var_truthy:ready",
				AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
			},
			{ID: "done", Terminal: true, EntryWhen: entryLeaf},
		},
	})
	h := newTransitionHarness(t, manifest)
	route := transitionRoute{manifest: manifest, phase: manifest.PhaseDefs[0], target: "done"}
	run := h.start(t, route)
	h.leaves.unmet = map[string]bool{entryLeaf: true}

	testutil.FailErr(t, "RecordTopologyStages", h.mgr.Phases.RecordTopologyStages(t.Context(), run.ID, map[string]string{"implement": "stage-out"}, seedStageWorkers(t, h.mgr, run.ID, "implement"), ""))
	if _, err := h.mgr.Phases.TryAutoAdvance(t.Context(), run.ID); err != nil {
		t.Fatalf("TryAutoAdvance with unmet entry_when err = %v, want nil", err)
	}
	held, vars := h.stored(t, run.ID)
	if held.CurrentPhase != "build" || !runstate.TopologyStageComplete(vars, "implement") {
		t.Fatalf("held run = phase:%s stageComplete:%v, want build/true", held.CurrentPhase, runstate.TopologyStageComplete(vars, "implement"))
	}

	h.leaves.unmet = nil
	advanced, err := h.mgr.Phases.TryAutoAdvance(t.Context(), run.ID)
	testutil.FailErr(t, "TryAutoAdvance once entry_when met", err)
	if advanced.CurrentPhase != "done" || advanced.Status != api.WorkflowRunStatusComplete {
		t.Fatalf("advanced run = phase:%s status:%s, want done/complete", advanced.CurrentPhase, advanced.Status)
	}
}

func TestReenteringTopologyBoundPhaseClearsPriorStageMark(t *testing.T) {
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "topo-reenter-clear", Version: "1.0.0",
		Phases: []string{"build", "review", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:                 "build",
				Next:               "review",
				BindTopologyStage:  "implement",
				CompleteWhen:       "var_truthy:ready",
				AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
			},
			{
				ID:                 "review",
				Next:               "done",
				AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
				Transitions: []workflowdef.PhaseTransitionDef{
					{ID: "rework", To: "build", Actors: []string{workflowdef.TransitionActorHuman}},
				},
			},
			{ID: "done", Terminal: true},
		},
	})
	h := newTransitionHarness(t, manifest)
	route := transitionRoute{manifest: manifest, phase: manifest.PhaseDefs[0], target: "review"}
	run := h.start(t, route)

	testutil.FailErr(t, "first RecordTopologyStages", h.mgr.Phases.RecordTopologyStages(t.Context(), run.ID, map[string]string{"implement": "first"}, seedStageWorkers(t, h.mgr, run.ID, "implement"), ""))
	_, err := h.mgr.Phases.TryAutoAdvance(t.Context(), run.ID)
	testutil.FailErr(t, "first TryAutoAdvance", err)
	inReview, _ := h.stored(t, run.ID)
	if inReview.CurrentPhase != "review" {
		t.Fatalf("phase after first stage = %s, want review", inReview.CurrentPhase)
	}

	reentered, err := h.mgr.Phases.FireTransition(t.Context(), run.ID, "rework", workflowdef.TransitionActorHuman)
	testutil.FailErr(t, "rework choice back to build", err)
	if reentered.CurrentPhase != "build" {
		t.Fatalf("phase after rework = %s, want build", reentered.CurrentPhase)
	}
	_, vars := h.stored(t, run.ID)
	if runstate.TopologyStageComplete(vars, "implement") {
		t.Fatal("stale topology_stages mark survived re-entry into build")
	}

	held, err := h.mgr.Phases.TryAutoAdvance(t.Context(), run.ID)
	testutil.FailErr(t, "TryAutoAdvance after re-entry", err)
	if held.CurrentPhase != "build" {
		t.Fatalf("re-entered phase auto-advanced from old stage mark to %s", held.CurrentPhase)
	}
}

func TestChoicePresentationMatchesFireTransitionMatrix(t *testing.T) {
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "choice-ui-matrix", Version: "1.0.0",
		Phases: []string{"work", "review", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "work",
				ActivityLabel: "Work",
				Transitions: []workflowdef.PhaseTransitionDef{
					{ID: "to_review", Label: "Review", To: "review", When: choiceLeaf, Actors: []string{workflowdef.TransitionActorHuman}},
				},
			},
			{ID: "review", ActivityLabel: "Review", EntryWhen: entryLeaf},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})
	cases := []struct {
		name      string
		setup     func(t *testing.T, h *transitionHarness, run *api.WorkflowRun) *api.WorkflowRun
		wantErr   error
		wantArmed bool
	}{
		{
			name:      "all_met",
			wantArmed: true,
		},
		{
			name: "edge_when_unmet",
			setup: func(_ *testing.T, h *transitionHarness, run *api.WorkflowRun) *api.WorkflowRun {
				h.leaves.unmet = map[string]bool{choiceLeaf: true}
				return run
			},
		},
		{
			name: "target_entry_unmet",
			setup: func(_ *testing.T, h *transitionHarness, run *api.WorkflowRun) *api.WorkflowRun {
				h.leaves.unmet = map[string]bool{entryLeaf: true}
				return run
			},
		},
		{
			name: "run_paused",
			setup: func(t *testing.T, h *transitionHarness, run *api.WorkflowRun) *api.WorkflowRun {
				run.Status = api.WorkflowRunStatusPaused
				testutil.FailErr(t, "pause run", runstatetest.Save(t.Context(), h.mgr.Store, run))
				paused, _ := h.stored(t, run.ID)
				return paused
			},
		},
		{
			name: "pending_user_input",
			setup: func(t *testing.T, h *transitionHarness, run *api.WorkflowRun) *api.WorkflowRun {
				_, err := h.mgr.Phases.Vars.Stamp(t.Context(), run.ID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
					vars = runstate.CloneVars(vars)
					vars["user_feedback"] = map[string]any{"work": map[string]any{"pending": true}}
					return vars, true, nil
				})
				testutil.FailErr(t, "stamp pending user_feedback", err)
				updated, _ := h.stored(t, run.ID)
				return updated
			},
		},
		{
			name: "edge_when_read_error",
			setup: func(_ *testing.T, h *transitionHarness, run *api.WorkflowRun) *api.WorkflowRun {
				h.leaves.failed = map[string]error{choiceLeaf: errInjectedRead}
				return run
			},
			wantErr: errInjectedRead,
		},
		{
			name: "target_entry_read_error",
			setup: func(_ *testing.T, h *transitionHarness, run *api.WorkflowRun) *api.WorkflowRun {
				h.leaves.failed = map[string]error{entryLeaf: errInjectedRead}
				return run
			},
			wantErr: errInjectedRead,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTransitionHarness(t, manifest)
			route := transitionRoute{manifest: manifest, phase: manifest.PhaseDefs[0], target: "review"}
			run := h.start(t, route)
			if tc.setup != nil {
				run = tc.setup(t, h, run)
			}
			ui, uiErr := h.mgr.Presentation.ComputeRunUI(t.Context(), run)
			if tc.wantErr != nil {
				if !errors.Is(uiErr, tc.wantErr) {
					t.Fatalf("ComputeRunUI err = %v, want %v", uiErr, tc.wantErr)
				}
				return
			}
			testutil.FailErr(t, "ComputeRunUI", uiErr)
			if len(ui.ChoiceTransitions) != 1 {
				t.Fatalf("ChoiceTransitions = %+v, want 1 choice", ui.ChoiceTransitions)
			}
			armed := ui.ChoiceTransitions[0].Armed
			if armed != tc.wantArmed {
				t.Fatalf("ChoiceTransitions[0].Armed = %v, want %v", armed, tc.wantArmed)
			}
			_, fireErr := h.mgr.Phases.FireTransition(t.Context(), run.ID, "to_review", workflowdef.TransitionActorHuman)
			if (fireErr == nil) != armed {
				t.Fatalf("FireTransition succeeded=%v != UI Armed=%v (err=%v)", fireErr == nil, armed, fireErr)
			}
		})
	}
}
