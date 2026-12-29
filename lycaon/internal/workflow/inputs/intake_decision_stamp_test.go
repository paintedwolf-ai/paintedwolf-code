package inputs_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflow "github.com/lycaon/lycaon/internal/workflow"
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

func startQuietRunInChoose(t *testing.T, ctx context.Context, mgr *workflow.RunManager) *api.WorkflowRun {
	t.Helper()
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	mgr.SetConditionRegistry(reg)
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "quiet-choose-flow",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "choose", CompleteWhen: "gates_satisfied", Next: "done"},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"quiet-choose-flow@1.0.0": manifest})
	run, err := startRun(ctx, mgr, "sess-1", "quiet-choose-flow", "1.0.0")
	testutil.FailErr(t, "startRun", err)
	return run
}

func TestFeedbackCardPhaseReentryPreservesPriorAnswerAndRetryIdempotency(t *testing.T) {
	mgr, store, _, _ := testManager(t)
	ctx := workflowCaller(t, store)
	run := startQuietRunInChoose(t, ctx, mgr)

	vars := runstate.SetDecisionPending(map[string]any{}, "choose", "Pick direction", []string{"alpha", "beta"})
	vars, card1 := runstate.StampPendingAnnouncement(run, vars)
	if card1 == nil {
		t.Fatal("first StampPendingAnnouncement returned nil card")
	}
	// Exact-retry control: repeated announcement append with the same card yields one transcript row.
	mgr.Feedback.Cards.AppendAnnouncement(ctx, "sess-1", card1)
	mgr.Feedback.Cards.AppendAnnouncement(ctx, "sess-1", card1)
	msgs, err := store.Transcript.GetMessages(ctx, "sess-1")
	testutil.FailErr(t, "GetMessages after visit 1 retry", err)
	if fb := feedbackMessages(msgs); len(fb) != 1 || fb[0].ID != card1.ID || fb[0].WorkflowFeedback.Answer != "" {
		t.Fatalf("visit 1 retry cards = %+v want 1 open card %s", fb, card1.ID)
	}

	mgr.Feedback.Cards.StampFeedbackAnswer(ctx, "sess-1", run.ID, "choose", "alpha — first note", "person-1")

	// Re-latching the same phase produces a new card ID; repeated stamp before re-latch is a no-op.
	vars = runstate.SetDecisionPending(vars, "choose", "Pick direction", []string{"alpha", "beta"})
	vars, card2 := runstate.StampPendingAnnouncement(run, vars)
	if card2 == nil {
		t.Fatal("second StampPendingAnnouncement returned nil card")
	}
	if card2.ID == card1.ID {
		t.Fatalf("re-entry reused first card ID %q", card1.ID)
	}
	if _, dup := runstate.StampPendingAnnouncement(run, vars); dup != nil {
		t.Fatalf("duplicate StampPendingAnnouncement emitted extra card %+v", dup)
	}

	// Exact-retry control on visit 2 still yields one new card (2 total).
	mgr.Feedback.Cards.AppendAnnouncement(ctx, "sess-1", card2)
	mgr.Feedback.Cards.AppendAnnouncement(ctx, "sess-1", card2)
	msgs, err = store.Transcript.GetMessages(ctx, "sess-1")
	testutil.FailErr(t, "GetMessages before visit 2 answer", err)
	fb := feedbackMessages(msgs)
	if len(fb) != 2 {
		t.Fatalf("before visit 2 answer: got %d cards want 2", len(fb))
	}
	if fb[0].ID != card1.ID || fb[0].WorkflowFeedback.Answer != "alpha — first note" {
		t.Fatalf("card[0] before visit 2 answer = %+v", fb[0].WorkflowFeedback)
	}
	if fb[1].ID != card2.ID || fb[1].WorkflowFeedback.Answer != "" {
		t.Fatalf("card[1] before visit 2 answer = %+v want open card %s", fb[1].WorkflowFeedback, card2.ID)
	}

	// Second answer lands on card 2 without altering card 1.
	mgr.Feedback.Cards.StampFeedbackAnswer(ctx, "sess-1", run.ID, "choose", "beta — second note", "person-1")
	msgs, err = store.Transcript.GetMessages(ctx, "sess-1")
	testutil.FailErr(t, "GetMessages after visit 2 answer", err)
	fb = feedbackMessages(msgs)
	if len(fb) != 2 {
		t.Fatalf("after visit 2 answer: got %d cards want 2", len(fb))
	}
	if fb[0].ID != card1.ID || fb[0].WorkflowFeedback.Answer != "alpha — first note" {
		t.Fatalf("card[0] altered after visit 2 answer: %+v", fb[0].WorkflowFeedback)
	}
	if fb[1].ID != card2.ID || fb[1].WorkflowFeedback.Answer != "beta — second note" {
		t.Fatalf("card[1] after visit 2 answer = %+v want beta — second note", fb[1].WorkflowFeedback)
	}
}

func TestFeedbackCardPreUpgradeReentryPreservesPriorAnswer(t *testing.T) {
	mgr, store, _, _ := testManager(t)
	ctx := workflowCaller(t, store)
	run := startQuietRunInChoose(t, ctx, mgr)

	// Simulate a run saved before sequence tracking: answered decision entry and legacy card ID, no sequence key.
	legacyID := runstate.AnnouncementMessageID(run.ID, "choose")
	legacyVars := map[string]any{
		"user_decision": map[string]any{
			"choose": map[string]any{
				"prompt":  "Pick direction",
				"options": []string{"alpha", "beta"},
				"pending": false,
				"choice":  "alpha",
			},
		},
		"feedback_announced:choose": true,
	}
	legacyCard := &api.Message{
		ID:            legacyID,
		Role:          api.MessageRoleSystem,
		Kind:          api.MessageKindWorkflowFeedback,
		Visibility:    api.MessageVisibilityTranscript,
		Content:       "Pick direction",
		WorkflowRunID: run.ID,
		WorkflowFeedback: &api.WorkflowFeedbackMeta{
			PhaseID:      "choose",
			Prompt:       "Pick direction",
			ResponseType: api.FeedbackResponseSingleChoice,
			Options:      []string{"alpha", "beta"},
			Answer:       "alpha — pre-upgrade",
			ResolvedBy:   "user",
		},
	}
	mgr.Feedback.Cards.AppendAnnouncement(ctx, "sess-1", legacyCard)

	// Re-entering choose after upgrade must treat the existing entry as seq 1 and emit seq 2.
	vars := runstate.SetDecisionPending(legacyVars, "choose", "Pick direction", []string{"alpha", "beta"})
	_, card2 := runstate.StampPendingAnnouncement(run, vars)
	if card2 == nil {
		t.Fatal("re-entry StampPendingAnnouncement returned nil card")
	}
	if card2.ID == legacyID {
		t.Fatalf("pre-upgrade re-entry reused answered card ID %q", legacyID)
	}

	// Exact-retry control on upgraded re-entry yields one new open card (2 total).
	mgr.Feedback.Cards.AppendAnnouncement(ctx, "sess-1", card2)
	mgr.Feedback.Cards.AppendAnnouncement(ctx, "sess-1", card2)
	msgs, err := store.Transcript.GetMessages(ctx, "sess-1")
	testutil.FailErr(t, "GetMessages before upgraded re-entry answer", err)
	fb := feedbackMessages(msgs)
	if len(fb) != 2 || fb[0].ID != legacyID || fb[0].WorkflowFeedback.Answer != "alpha — pre-upgrade" {
		t.Fatalf("cards before upgraded answer = %+v", fb)
	}
	if fb[1].ID != card2.ID || fb[1].WorkflowFeedback.Answer != "" {
		t.Fatalf("card[1] before upgraded answer = %+v want open card %s", fb[1].WorkflowFeedback, card2.ID)
	}

	// Answering lands on the new card without altering the pre-upgrade answered card.
	mgr.Feedback.Cards.StampFeedbackAnswer(ctx, "sess-1", run.ID, "choose", "beta — post-upgrade", "person-1")
	msgs, err = store.Transcript.GetMessages(ctx, "sess-1")
	testutil.FailErr(t, "GetMessages after upgraded re-entry answer", err)
	fb = feedbackMessages(msgs)
	if len(fb) != 2 {
		t.Fatalf("after upgraded answer: got %d cards want 2", len(fb))
	}
	if fb[0].ID != legacyID || fb[0].WorkflowFeedback.Answer != "alpha — pre-upgrade" {
		t.Fatalf("pre-upgrade card altered: %+v", fb[0].WorkflowFeedback)
	}
	if fb[1].ID != card2.ID || fb[1].WorkflowFeedback.Answer != "beta — post-upgrade" {
		t.Fatalf("post-upgrade card = %+v want beta — post-upgrade", fb[1].WorkflowFeedback)
	}
}

func TestFeedbackCardEndToEndPhaseReentry(t *testing.T) {
	mgr, store, _, _ := testManager(t)
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	mgr.SetConditionRegistry(reg)
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "reenter-choice-phase",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "choose",
				OnEnter: workflowdef.PhaseOnEnter{
					RequestUserFeedback: &workflowdef.UserFeedbackPrompt{
						Prompt:       "Pick direction",
						ResponseType: api.FeedbackResponseSingleChoice,
						Options:      []string{"alpha", "beta"},
					},
				},
				CompleteWhen:       "gates_satisfied",
				Gates:              []string{"user_decision_received:choose"},
				AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
				Next:               "review",
			},
			{
				ID:           "review",
				CompleteWhen: "gates_satisfied",
				Next:         "choose",
			},
		},
	})
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"reenter-choice-phase@1.0.0": manifest})
	ctx := workflowCaller(t, store)
	run, err := startRun(ctx, mgr, "sess-1", "reenter-choice-phase", "1.0.0")
	testutil.FailErr(t, "startRun", err)

	// Visit 1: answer choose -> advances to review.
	run, err = mgr.Feedback.ResolveUserDecision(ctx, "sess-1", run.ID, "choose", []string{"alpha"}, "visit-1")
	testutil.FailErr(t, "visit 1 ResolveUserDecision", err)
	if run.CurrentPhase != "review" {
		t.Fatalf("after visit 1 phase = %q want review", run.CurrentPhase)
	}

	// Re-enter choose from review.
	run, err = mgr.Phases.Advance(ctx, run.ID)
	testutil.FailErr(t, "re-enter choose", err)
	if run.CurrentPhase != "choose" {
		t.Fatalf("re-entered phase = %q want choose", run.CurrentPhase)
	}

	// Real transcript shows visit 1 answered and visit 2 open with a distinct ID.
	msgs, err := store.Transcript.GetMessages(ctx, "sess-1")
	testutil.FailErr(t, "GetMessages on re-entry", err)
	fb := feedbackMessages(msgs)
	if len(fb) != 2 || fb[0].ID == fb[1].ID {
		t.Fatalf("on re-entry cards = %+v want 2 distinct cards", fb)
	}
	if fb[0].WorkflowFeedback.Answer != "alpha — visit-1" || fb[1].WorkflowFeedback.Answer != "" {
		t.Fatalf("on re-entry answers = [%q, %q] want [alpha — visit-1, \"\"]", fb[0].WorkflowFeedback.Answer, fb[1].WorkflowFeedback.Answer)
	}

	// Visit 2: answer choose -> lands on second card without altering first card.
	run, err = mgr.Feedback.ResolveUserDecision(ctx, "sess-1", run.ID, "choose", []string{"beta"}, "visit-2")
	testutil.FailErr(t, "visit 2 ResolveUserDecision", err)
	if run.CurrentPhase != "review" {
		t.Fatalf("after visit 2 phase = %q want review", run.CurrentPhase)
	}
	msgs, err = store.Transcript.GetMessages(ctx, "sess-1")
	testutil.FailErr(t, "GetMessages after visit 2", err)
	fb = feedbackMessages(msgs)
	if len(fb) != 2 || fb[0].ID == fb[1].ID {
		t.Fatalf("after visit 2 cards = %+v want 2 distinct cards", fb)
	}
	if fb[0].WorkflowFeedback.Answer != "alpha — visit-1" {
		t.Fatalf("visit 1 card altered: %+v", fb[0].WorkflowFeedback)
	}
	if fb[1].WorkflowFeedback.Answer != "beta — visit-2" {
		t.Fatalf("visit 2 card answer = %q want beta — visit-2", fb[1].WorkflowFeedback.Answer)
	}
}
