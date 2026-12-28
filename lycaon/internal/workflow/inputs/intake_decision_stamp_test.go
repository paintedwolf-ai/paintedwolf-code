package inputs_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type afterGetRunsRepo struct {
	runstate.RunsRepository
	triggered bool
	onGet     func(ctx context.Context, run *api.WorkflowRun) error
}

func (r *afterGetRunsRepo) Get(ctx context.Context, id string) (*api.WorkflowRun, error) {
	run, err := r.RunsRepository.Get(ctx, id)
	if err != nil || run == nil || r.triggered || r.onGet == nil {
		return run, err
	}
	r.triggered = true
	snapshot := *run
	if hookErr := r.onGet(ctx, &snapshot); hookErr != nil {
		return nil, hookErr
	}
	return &snapshot, nil
}

func sharedIntakeKeyManifest() workflowdef.Manifest {
	return workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "shared-intake-key-stamp",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:           "phase_a",
				Intake:       []string{"change_size"},
				CompleteWhen: "gates_satisfied",
				Next:         "phase_b",
			},
			{
				ID:                 "phase_b",
				Intake:             []string{"change_size"},
				CompleteWhen:       "gates_satisfied",
				Gates:              []string{"user_decision_received:change_size"},
				AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
				Next:               "done",
			},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
}

func TestResolveIntakeDecisionRevalidatesInsideStampLock(t *testing.T) {
	t.Run("same-phase revision drift between initial read and stamp lock is rejected", func(t *testing.T) {
		mgr, store, _, _ := testManager(t)
		reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
		testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
		mgr.SetConditionRegistry(reg)
		mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
			"shared-intake-key-stamp@1.0.0": sharedIntakeKeyManifest(),
		})
		ctx := workflowCaller(t, store)
		run, err := startRun(ctx, mgr, "sess-1", "shared-intake-key-stamp", "1.0.0")
		testutil.FailErr(t, "startRun", err)
		if run.CurrentPhase != "phase_a" {
			t.Fatalf("initial phase = %q want phase_a", run.CurrentPhase)
		}
		initialRev := run.Revision

		baseRuns := mgr.Feedback.Runs
		var driftedRev int64
		mgr.Feedback.Runs = &afterGetRunsRepo{
			RunsRepository: baseRuns,
			onGet: func(_ context.Context, _ *api.WorkflowRun) error {
				mgr.Feedback.Runs = baseRuns
				bumped, bumpErr := mgr.Vars.Stamp(ctx, run.ID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
					next := runstate.CloneVars(vars)
					next["concurrent_marker"] = "updated"
					return next, true, nil
				})
				if bumpErr != nil {
					return bumpErr
				}
				driftedRev = bumped.Revision
				return nil
			},
		}

		// Initial read sees initialRev (outer check passes), but Stamp sees driftedRev in the same phase.
		_, err = mgr.Feedback.ResolveUserDecision(
			runstate.WithExpectedRevision(ctx, initialRev),
			"sess-1", run.ID, "change_size", []string{"medium"}, "stale-rev note",
		)
		if !errors.Is(err, runstate.ErrRevisionConflict) {
			t.Fatalf("stale-revision err = %v want ErrRevisionConflict", err)
		}

		reloaded, err := mgr.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "reload run", err)
		if reloaded.CurrentPhase != "phase_a" || reloaded.Revision != driftedRev {
			t.Fatalf("refused submit mutated run: phase=%q rev=%d want phase_a rev=%d", reloaded.CurrentPhase, reloaded.Revision, driftedRev)
		}
		vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
		testutil.FailErr(t, "reload vars", err)
		if got, _ := runstate.DotPathString(vars, "intake.change_size"); got != "" {
			t.Fatalf("refused submit recorded intake.change_size=%q want empty", got)
		}
		msgs, err := store.Transcript.GetMessages(ctx, "sess-1")
		testutil.FailErr(t, "GetMessages", err)
		if fb := feedbackMessages(msgs); len(fb) != 1 || fb[0].WorkflowFeedback == nil || fb[0].WorkflowFeedback.Answer != "" {
			t.Fatalf("refused submit stamped card answer: %+v", fb)
		}

		// Control: submitting with the current revision succeeds in phase_a.
		answered, err := mgr.Feedback.ResolveUserDecision(
			runstate.WithExpectedRevision(ctx, driftedRev),
			"sess-1", run.ID, "change_size", []string{"small"}, "fresh-rev note",
		)
		testutil.FailErr(t, "fresh ResolveUserDecision", err)
		if answered.CurrentPhase != "phase_a" {
			t.Fatalf("fresh phase = %q want phase_a", answered.CurrentPhase)
		}
		varsAfter, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
		testutil.FailErr(t, "reload vars after control", err)
		if got, _ := runstate.DotPathString(varsAfter, "intake.change_size"); got != "small" {
			t.Fatalf("control intake.change_size = %q want small", got)
		}
	})

	t.Run("phase progression with shared intake key between initial read and stamp lock is rejected without expected revision", func(t *testing.T) {
		mgr, store, _, _ := testManager(t)
		reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
		testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
		mgr.SetConditionRegistry(reg)
		mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
			"shared-intake-key-stamp@1.0.0": sharedIntakeKeyManifest(),
		})
		ctx := workflowCaller(t, store)
		run, err := startRun(ctx, mgr, "sess-1", "shared-intake-key-stamp", "1.0.0")
		testutil.FailErr(t, "startRun", err)
		if run.CurrentPhase != "phase_a" {
			t.Fatalf("initial phase = %q want phase_a", run.CurrentPhase)
		}

		baseRuns := mgr.Feedback.Runs
		var phaseBRun *api.WorkflowRun
		mgr.Feedback.Runs = &afterGetRunsRepo{
			RunsRepository: baseRuns,
			onGet: func(_ context.Context, _ *api.WorkflowRun) error {
				mgr.Feedback.Runs = baseRuns
				var advErr error
				phaseBRun, advErr = mgr.Phases.Advance(ctx, run.ID)
				return advErr
			},
		}

		// No expected revision on ctx isolates the phase check inside Stamp from revision conflict.
		_, err = mgr.Feedback.ResolveUserDecision(
			ctx, "sess-1", run.ID, "change_size", []string{"large"}, "stale phase-a submit",
		)
		if !errors.Is(err, runstate.ErrDecisionNotPending) {
			t.Fatalf("cross-phase stale submit err = %v want ErrDecisionNotPending", err)
		}
		if phaseBRun == nil || phaseBRun.CurrentPhase != "phase_b" {
			t.Fatalf("phase_a -> phase_b advance = %+v want phase_b", phaseBRun)
		}

		reloaded, err := mgr.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "reload run", err)
		if reloaded.CurrentPhase != "phase_b" || reloaded.Revision != phaseBRun.Revision {
			t.Fatalf("refused cross-phase submit mutated run: phase=%q rev=%d want phase_b rev=%d", reloaded.CurrentPhase, reloaded.Revision, phaseBRun.Revision)
		}
		vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
		testutil.FailErr(t, "reload vars", err)
		if got, _ := runstate.DotPathString(vars, "intake.change_size"); got != "" {
			t.Fatalf("intake.change_size = %q want empty (must not answer phase_b)", got)
		}
		if !runstate.DecisionPending(vars, "change_size") {
			t.Fatal("phase_b shared intake key must remain pending after stale phase_a refusal")
		}
		msgs, err := store.Transcript.GetMessages(ctx, "sess-1")
		testutil.FailErr(t, "GetMessages", err)
		for _, msg := range feedbackMessages(msgs) {
			if msg.WorkflowFeedback != nil && msg.WorkflowFeedback.Answer != "" {
				t.Fatalf("refused cross-phase submit stamped card answer: %+v", msg.WorkflowFeedback)
			}
		}

		// Control: answering phase_b directly succeeds and advances phase_b -> done.
		doneRun, err := mgr.Feedback.ResolveUserDecision(
			ctx, "sess-1", run.ID, "change_size", []string{"large"}, "phase-b answer",
		)
		testutil.FailErr(t, "phase_b ResolveUserDecision", err)
		if doneRun.CurrentPhase != "done" {
			t.Fatalf("final phase = %q want done", doneRun.CurrentPhase)
		}
	})
}
