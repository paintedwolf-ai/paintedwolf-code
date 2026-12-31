package inputs_test

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// A multi_choice phase: the choice-branch gate (user_decision:pick,blue) is satisfied by
// membership in the selected set, the run advances, and the question card records the answer.
func TestResolveMultiChoiceAdvancesAndStampsAnswer(t *testing.T) {
	mgr, store, _, _ := testManager(t)
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	mgr.SetConditionRegistry(reg)
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "choice-flow",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:                 "pick",
				CompleteWhen:       "user_decision:pick,blue",
				AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
				OnEnter: workflowdef.PhaseOnEnter{RequestUserFeedback: &workflowdef.UserFeedbackPrompt{
					Prompt:       "Pick colors",
					ResponseType: api.FeedbackResponseMultiChoice,
					Options:      []string{"red", "blue", "green"},
					AllowOther:   true,
				}},
				Next: "done",
			},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"choice-flow@1.0.0": manifest})
	ctx := workflowCaller(t, store)
	run, err := startRun(ctx, mgr, "sess-1", "choice-flow", "1.0.0")
	testutil.FailErr(t, "startRun", err)

	// Select two options plus a free-text Other value.
	run, err = mgr.Feedback.ResolveUserDecision(ctx, "sess-1", run.ID, "pick", []string{"blue", "green", "teal"}, "")
	testutil.FailErr(t, "ResolveUserDecision", err)
	if run.CurrentPhase != "done" {
		t.Fatalf("phase = %q want done (gate user_decision:pick,blue should match via membership)", run.CurrentPhase)
	}

	msgs, err := store.Transcript.GetMessages(ctx, "sess-1")
	testutil.FailErr(t, "GetMessages", err)
	fb := feedbackMessages(msgs)
	if len(fb) != 1 || fb[0].WorkflowFeedback == nil {
		t.Fatalf("want 1 feedback message with meta, got %d", len(fb))
	}
	if fb[0].WorkflowFeedback.Answer != "blue, green, teal" {
		t.Fatalf("answer = %q want %q", fb[0].WorkflowFeedback.Answer, "blue, green, teal")
	}

	// A stale/double submit on the already-resolved phase is a clean conflict, not a 500.
	if _, err := mgr.Feedback.ResolveUserDecision(ctx, "sess-1", run.ID, "pick", []string{"red"}, ""); !errors.Is(err, runstate.ErrDecisionNotPending) {
		t.Fatalf("double resolve err = %v want runstate.ErrDecisionNotPending", err)
	}
}

// allow_other lets a single_choice phase accept a value outside the declared options.
func TestResolveSingleChoiceRejectsUnknownWithoutAllowOther(t *testing.T) {
	mgr, _, _, _ := testManager(t)
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	mgr.SetConditionRegistry(reg)
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "single-flow",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:           "pick",
				CompleteWhen: "user_decision_received:pick",
				OnEnter: workflowdef.PhaseOnEnter{RequestUserFeedback: &workflowdef.UserFeedbackPrompt{
					Prompt:       "Pick one",
					ResponseType: api.FeedbackResponseSingleChoice,
					Options:      []string{"red", "blue"},
				}},
				Next: "done",
			},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"single-flow@1.0.0": manifest})
	ctx := context.Background()
	run, err := startRun(ctx, mgr, "sess-1", "single-flow", "1.0.0")
	testutil.FailErr(t, "startRun", err)
	if _, err := mgr.Feedback.ResolveUserDecision(ctx, "sess-1", run.ID, "pick", []string{"purple"}, ""); err == nil {
		t.Fatal("expected rejection of non-option choice when allow_other is false")
	}
	if _, err := mgr.Feedback.ResolveUserDecision(ctx, "sess-1", run.ID, "pick", []string{"blue", "red"}, ""); err == nil {
		t.Fatal("expected single_choice to reject multiple selections")
	}
}

type interceptRunsRepo struct {
	runstate.RunsRepository
	afterGet func()
}

func (r *interceptRunsRepo) Get(ctx context.Context, id string) (*api.WorkflowRun, error) {
	run, err := r.RunsRepository.Get(ctx, id)
	if err == nil && r.afterGet != nil {
		fn := r.afterGet
		r.afterGet = nil
		fn()
	}
	return run, err
}

func sharedKeyIntakeManifest() workflowdef.Manifest {
	return workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "shared-intake-phases",
		Version: "1.0.0",
		Controls: workflowdef.ManifestControls{
			PhaseAdvance: workflowdef.PhaseAdvanceHost,
		},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:           "phase-a",
				Intake:       []string{"change_size"},
				CompleteWhen: "user_feedback_received:skip-a",
				Next:         "phase-b",
			},
			{
				ID:                 "phase-b",
				Intake:             []string{"change_size"},
				CompleteWhen:       "user_decision_received:change_size",
				AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
				Next:               "done",
			},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
}

func TestPhaseAnswerRejectedForStalePhaseAndBindsCardMessage(t *testing.T) {
	mgr, store, _, _ := testManager(t)
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	mgr.SetConditionRegistry(reg)
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		"shared-intake-phases@1.0.0": sharedKeyIntakeManifest(),
	})
	ctx := workflowCaller(t, store)
	run, err := startRun(ctx, mgr, "sess-1", "shared-intake-phases", "1.0.0")
	testutil.FailErr(t, "startRun", err)
	if run.CurrentPhase != "phase-a" {
		t.Fatalf("phase = %q, want phase-a", run.CurrentPhase)
	}

	// Move from phase-a to phase-b while the same intake question key remains open.
	// Entering phase-b posts a second card for "change_size" with its own message ID.
	_, err = mgr.Vars.Stamp(ctx, run.ID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		return runstate.SetFeedbackResponse(vars, "skip-a", "advance"), true, nil
	})
	testutil.FailErr(t, "satisfy phase-a gate", err)
	run, err = mgr.Phases.Advance(ctx, run.ID)
	testutil.FailErr(t, "advance phase-a to phase-b", err)
	if run.CurrentPhase != "phase-b" {
		t.Fatalf("phase = %q, want phase-b", run.CurrentPhase)
	}

	msgsBefore, err := store.Transcript.GetMessages(ctx, "sess-1")
	testutil.FailErr(t, "GetMessages before", err)
	fbBefore := feedbackMessages(msgsBefore)
	if len(fbBefore) != 2 {
		t.Fatalf("feedback cards = %d, want 2", len(fbBefore))
	}
	cardA, cardB := fbBefore[0], fbBefore[1]
	if cardA.ID == cardB.ID {
		t.Fatalf("distinct phase cards reused message ID %q", cardA.ID)
	}

	revB := run.Revision
	// Answering phase-a with phase-b's revision must be refused without mutating phase-b.
	if _, err := mgr.Feedback.ResolveUserFeedback(runstate.WithExpectedRevision(ctx, revB), "sess-1", run.ID, "phase-a", "large"); !errors.Is(err, runstate.ErrFeedbackNotPending) {
		t.Fatalf("stale phase-a answer err = %v, want ErrFeedbackNotPending", err)
	}
	stillB, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get run after stale phase-a", err)
	if stillB.CurrentPhase != "phase-b" || stillB.Revision != revB {
		t.Fatalf("run mutated by stale phase-a answer: phase=%q rev=%d want phase-b rev=%d", stillB.CurrentPhase, stillB.Revision, revB)
	}
	varsAfterRefusal, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "vars after refusal", err)
	if !runstate.DecisionPending(varsAfterRefusal, "change_size") {
		t.Fatal("phase-b question is no longer pending after refused phase-a answer")
	}

	// Answering the current phase (phase-b) with revB succeeds and stamps only cardB.
	run, err = mgr.Feedback.ResolveUserFeedback(runstate.WithExpectedRevision(ctx, revB), "sess-1", run.ID, "phase-b", "medium")
	testutil.FailErr(t, "resolve phase-b", err)
	if run.CurrentPhase != "done" {
		t.Fatalf("phase = %q, want done", run.CurrentPhase)
	}
	msgsAfter, err := store.Transcript.GetMessages(ctx, "sess-1")
	testutil.FailErr(t, "GetMessages after", err)
	fbAfter := feedbackMessages(msgsAfter)
	if len(fbAfter) != 2 {
		t.Fatalf("feedback cards after = %d, want 2", len(fbAfter))
	}
	if fbAfter[0].ID != cardA.ID || fbAfter[0].WorkflowFeedback.Answer != "" {
		t.Fatalf("cardA was modified: id=%q answer=%q", fbAfter[0].ID, fbAfter[0].WorkflowFeedback.Answer)
	}
	if fbAfter[1].ID != cardB.ID || fbAfter[1].WorkflowFeedback.Answer != "medium" {
		t.Fatalf("cardB not stamped: id=%q answer=%q want medium", fbAfter[1].ID, fbAfter[1].WorkflowFeedback.Answer)
	}
}

func TestAnswerRefusesConcurrentRevisionChangeBetweenReadAndLock(t *testing.T) {
	for _, tc := range []struct {
		name     string
		decision bool
	}{
		{"text_feedback", false},
		{"choice_decision", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, store, _, _ := testManager(t)
			reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
			testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
			mgr.SetConditionRegistry(reg)
			prompt := &workflowdef.UserFeedbackPrompt{Prompt: "Answer now"}
			gate := "user_feedback_received:ask"
			if tc.decision {
				prompt.ResponseType = api.FeedbackResponseSingleChoice
				prompt.Options = []string{"alpha", "beta"}
				gate = "user_decision_received:ask"
			}
			manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
				ID:      "race-flow",
				Version: "1.0.0",
				PhaseDefs: []workflowdef.PhaseDef{
					{
						ID:                 "ask",
						CompleteWhen:       gate,
						AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
						OnEnter:            workflowdef.PhaseOnEnter{RequestUserFeedback: prompt},
						Next:               "done",
					},
					{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
				},
			})
			mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"race-flow@1.0.0": manifest})
			ctx := workflowCaller(t, store)
			run, err := startRun(ctx, mgr, "sess-1", "race-flow", "1.0.0")
			testutil.FailErr(t, "startRun", err)
			readRev := run.Revision

			// Inject a real revision bump after Runs.Get reads readRev, before Vars.Stamp acquires the lock.
			origRuns := mgr.Feedback.Runs
			mgr.Feedback.Runs = &interceptRunsRepo{
				RunsRepository: origRuns,
				afterGet: func() {
					_, stampErr := mgr.Vars.Stamp(ctx, run.ID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
						return runstate.SetHostVar(vars, "concurrent.marker", "written"), true, nil
					})
					testutil.FailErr(t, "concurrent revision bump", stampErr)
				},
			}

			revCtx := runstate.WithExpectedRevision(ctx, readRev)
			if tc.decision {
				_, err = mgr.Feedback.ResolveUserDecision(revCtx, "sess-1", run.ID, "ask", []string{"alpha"}, "")
			} else {
				_, err = mgr.Feedback.ResolveUserFeedback(revCtx, "sess-1", run.ID, "ask", "hello")
			}
			if !errors.Is(err, runstate.ErrRevisionConflict) {
				t.Fatalf("err = %v, want ErrRevisionConflict", err)
			}
			after, err := origRuns.Get(ctx, run.ID)
			testutil.FailErr(t, "get run after conflict", err)
			if after.CurrentPhase != "ask" || after.Revision != readRev+1 {
				t.Fatalf("run changed unexpectedly: phase=%q rev=%d want ask rev=%d", after.CurrentPhase, after.Revision, readRev+1)
			}
		})
	}
}

func TestChatAnswerWithoutRevisionStillResolves(t *testing.T) {
	mgr, store, _, _ := testManager(t)
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	mgr.SetConditionRegistry(reg)
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		"shared-intake-phases@1.0.0": sharedKeyIntakeManifest(),
	})
	ctx := workflowCaller(t, store)
	run, err := startRun(ctx, mgr, "sess-1", "shared-intake-phases", "1.0.0")
	testutil.FailErr(t, "startRun", err)
	_, err = mgr.Vars.Stamp(ctx, run.ID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		return runstate.SetFeedbackResponse(vars, "skip-a", "advance"), true, nil
	})
	testutil.FailErr(t, "satisfy phase-a gate", err)
	run, err = mgr.Phases.Advance(ctx, run.ID)
	testutil.FailErr(t, "advance to phase-b", err)
	if run.CurrentPhase != "phase-b" {
		t.Fatalf("phase = %q, want phase-b", run.CurrentPhase)
	}

	// Chat reply has no expected revision in context and must still resolve the active intake question.
	if err := mgr.Feedback.TryResolveUserFeedback(context.Background(), "sess-1", "chat-msg-1", testutil.HostOwner().ID, "small"); err != nil {
		testutil.FailErr(t, "TryResolveUserFeedback without revision", err)
	}
	after, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get run after chat reply", err)
	if after.CurrentPhase != "done" {
		t.Fatalf("phase = %q, want done", after.CurrentPhase)
	}
}

func requestRaceManifest() workflowdef.Manifest {
	return workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "request-race-flow",
		Version: "1.0.0",
		Request: &workflowdef.ManifestRequest{
			Cadence:  workflowdef.RequestCadenceEachTurn,
			Question: "What should we work on next?",
		},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", CompleteWhen: "orchestration_complete"},
		},
	})
}

func TestResolveWorkflowRequestRefusesStaleSequenceBetweenReadAndLock(t *testing.T) {
	mgr, store, _, _ := testManager(t)
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	mgr.SetConditionRegistry(reg)
	manifest := requestRaceManifest()
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"request-race-flow@1.0.0": manifest})
	ctx := workflowCaller(t, store)
	run, err := startRun(ctx, mgr, "sess-1", "request-race-flow", "1.0.0")
	testutil.FailErr(t, "startRun", err)

	// The start carried request sequence 1; an empty submit opens sequence 2.
	_, _, _, err = mgr.Requests.PrepareUserRequest(ctx, "sess-1", "")
	testutil.FailErr(t, "PrepareUserRequest seq 2", err)

	// Between reading the pending sequence and locking Vars.Stamp, request 2 is answered and request 3 opens.
	origRuns := mgr.Feedback.Runs
	advanced := false
	mgr.Feedback.Runs = &interceptRunsRepo{
		RunsRepository: origRuns,
		afterGet: func() {
			if advanced {
				return
			}
			advanced = true
			_, stampErr := mgr.Vars.Stamp(ctx, run.ID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
				vars = runstate.SetFeedbackResponse(vars, runstate.WorkflowRequestFeedbackID, "first answer")
				vars = runstate.SetRequestState(vars, manifest.Request, runstate.RequestStatusResolved, "first answer", "answer", 2, true)
				vars = runstate.SetRequestState(vars, manifest.Request, runstate.RequestStatusPending, "", "", 3, true)
				vars = runstate.SetFeedbackPending(vars, runstate.WorkflowRequestFeedbackID, manifest.Request.Question)
				return vars, true, nil
			})
			testutil.FailErr(t, "advance request to sequence 3", stampErr)
		},
	}

	// An answer to request 2 must not be stored onto request 3.
	_, err = mgr.Feedback.ResolveUserFeedback(ctx, "sess-1", run.ID, runstate.WorkflowRequestFeedbackID, "stale answer for seq 2")
	if !errors.Is(err, runstate.ErrFeedbackNotPending) {
		t.Fatalf("ResolveUserFeedback for superseded request err = %v, want ErrFeedbackNotPending", err)
	}
	varsAfter, err := origRuns.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars after stale request answer", err)
	stateAfter, ok := runstate.RequestStateFromVars(varsAfter)
	if !ok || stateAfter.Sequence != 3 || stateAfter.Status != runstate.RequestStatusPending {
		t.Fatalf("request state after refused stale answer = %+v (ok=%v), want pending sequence 3", stateAfter, ok)
	}
}

func TestResolveWorkflowRequestAcceptsUnrelatedWriteBetweenReadAndLock(t *testing.T) {
	mgr, store, _, _ := testManager(t)
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	mgr.SetConditionRegistry(reg)
	manifest := requestRaceManifest()
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"request-race-flow@1.0.0": manifest})
	ctx := workflowCaller(t, store)
	run, err := startRun(ctx, mgr, "sess-1", "request-race-flow", "1.0.0")
	testutil.FailErr(t, "startRun", err)

	// The start carried request sequence 1; an empty submit opens sequence 2.
	_, _, _, err = mgr.Requests.PrepareUserRequest(ctx, "sess-1", "")
	testutil.FailErr(t, "PrepareUserRequest seq 2", err)

	// Store an unrelated host var between reading the run and locking Vars.Stamp.
	origRuns := mgr.Feedback.Runs
	wroteUnrelated := false
	mgr.Feedback.Runs = &interceptRunsRepo{
		RunsRepository: origRuns,
		afterGet: func() {
			if wroteUnrelated {
				return
			}
			wroteUnrelated = true
			_, stampErr := mgr.Vars.Stamp(ctx, run.ID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
				return runstate.SetHostVar(vars, "unrelated.marker", "written"), true, nil
			})
			testutil.FailErr(t, "stamp unrelated host var", stampErr)
		},
	}

	// Same request sequence is still pending, so the answer must succeed.
	_, err = mgr.Feedback.ResolveUserFeedback(ctx, "sess-1", run.ID, runstate.WorkflowRequestFeedbackID, "answer for seq 2")
	testutil.FailErr(t, "ResolveUserFeedback after unrelated write", err)
	varsAfter, err := origRuns.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars after accepted answer", err)
	stateAfter, ok := runstate.RequestStateFromVars(varsAfter)
	if !ok || stateAfter.Sequence != 2 || stateAfter.Status != runstate.RequestStatusResolved || stateAfter.Text != "answer for seq 2" {
		t.Fatalf("request state after accepted answer = %+v (ok=%v), want resolved seq 2", stateAfter, ok)
	}
}

type failingVarsRunsRepo struct {
	runstate.RunsRepository
	varsErr error
}

func (r *failingVarsRunsRepo) GetScaffoldVars(context.Context, string) (map[string]any, error) {
	return nil, r.varsErr
}

func TestResolveWorkflowRequestReturnsGetScaffoldVarsError(t *testing.T) {
	mgr, store, _, _ := testManager(t)
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	mgr.SetConditionRegistry(reg)
	manifest := requestRaceManifest()
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"request-race-flow@1.0.0": manifest})
	ctx := workflowCaller(t, store)
	run, err := startRun(ctx, mgr, "sess-1", "request-race-flow", "1.0.0")
	testutil.FailErr(t, "startRun", err)

	_, _, _, err = mgr.Requests.PrepareUserRequest(ctx, "sess-1", "")
	testutil.FailErr(t, "PrepareUserRequest seq 2", err)

	origRuns := mgr.Feedback.Runs
	wantErr := errors.New("scaffold vars unavailable")
	mgr.Feedback.Runs = &failingVarsRunsRepo{RunsRepository: origRuns, varsErr: wantErr}

	_, err = mgr.Feedback.ResolveUserFeedback(ctx, "sess-1", run.ID, runstate.WorkflowRequestFeedbackID, "answer for seq 2")
	if !errors.Is(err, wantErr) {
		t.Fatalf("ResolveUserFeedback err = %v, want %v", err, wantErr)
	}
	varsAfter, err := origRuns.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars after error", err)
	stateAfter, ok := runstate.RequestStateFromVars(varsAfter)
	if !ok || stateAfter.Sequence != 2 || stateAfter.Status != runstate.RequestStatusPending {
		t.Fatalf("request state after GetScaffoldVars error = %+v (ok=%v), want pending seq 2", stateAfter, ok)
	}
}

func TestTryResolveUserFeedbackRefusesStaleSequenceBetweenReadAndLock(t *testing.T) {
	mgr, store, _, _ := testManager(t)
	reg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	mgr.SetConditionRegistry(reg)
	manifest := requestRaceManifest()
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"request-race-flow@1.0.0": manifest})
	ctx := workflowCaller(t, store)
	run, err := startRun(ctx, mgr, "sess-1", "request-race-flow", "1.0.0")
	testutil.FailErr(t, "startRun", err)

	// The start carried request sequence 1; an empty submit opens sequence 2.
	_, _, _, err = mgr.Requests.PrepareUserRequest(ctx, "sess-1", "")
	testutil.FailErr(t, "PrepareUserRequest seq 2", err)

	// Also verify ResolveWorkflowRequest refuses non-positive expectedSequence directly.
	if _, err := mgr.Requests.ResolveWorkflowRequest(ctx, testutil.HostOwner().ID, "sess-1", run, manifest, "bad seq", 0); !errors.Is(err, runstate.ErrFeedbackNotPending) {
		t.Fatalf("ResolveWorkflowRequest(seq=0) err = %v, want ErrFeedbackNotPending", err)
	}

	// Between TryResolveUserFeedback's vars read and Vars.Stamp lock, advance to sequence 3.
	origRuns := mgr.Feedback.Runs
	advanced := false
	mgr.Feedback.Runs = &interceptRunsRepo{
		RunsRepository: origRuns,
		afterGet: func() {
			if advanced {
				return
			}
			advanced = true
			_, resolveErr := mgr.Requests.ResolveWorkflowRequest(ctx, testutil.HostOwner().ID, "sess-1", run, manifest, "answer for seq 2", 2)
			testutil.FailErr(t, "concurrent resolve seq 2", resolveErr)
			_, _, _, prepErr := mgr.Requests.PrepareUserRequest(ctx, "sess-1", "")
			testutil.FailErr(t, "concurrent open seq 3", prepErr)
		},
	}

	err = mgr.Feedback.TryResolveUserFeedback(ctx, "sess-1", "chat-msg-stale", testutil.HostOwner().ID, "stale chat reply for seq 2")
	if !errors.Is(err, runstate.ErrFeedbackNotPending) {
		t.Fatalf("TryResolveUserFeedback stale sequence err = %v, want ErrFeedbackNotPending", err)
	}
	varsAfter, err := origRuns.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars after refused chat reply", err)
	stateAfter, ok := runstate.RequestStateFromVars(varsAfter)
	if !ok || stateAfter.Sequence != 3 || stateAfter.Status != runstate.RequestStatusPending {
		t.Fatalf("request state after refused chat reply = %+v (ok=%v), want pending seq 3", stateAfter, ok)
	}
}
