package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/boolexpr"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPlanCritiqueLeaveSurvivesFinalize(t *testing.T) {
	reg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	m, err := reg.Get("plan", "1.0.1")
	testutil.FailErr(t, "Get plan", err)
	review, ok := m.PhaseByID("review")
	if !ok {
		t.Fatal("review must survive FinalizeManifest")
	}
	if review.ReviewLoop == nil || strings.TrimSpace(review.ReviewLoop.EvidenceKey) != "plan_review" {
		t.Fatalf("review_loop = %+v", review.ReviewLoop)
	}
	for _, id := range m.Phases {
		if id == "review" {
			t.Fatal("review must stay off next-only Phases spine")
		}
	}
	approve, ok := m.PhaseByID("approve")
	if !ok {
		t.Fatal("missing approve")
	}
	edge, ok := approve.TransitionByID("critique")
	if !ok || edge.To != "review" {
		t.Fatalf("critique edge = %+v", edge)
	}
	expand, _ := m.PhaseByID("expand")
	if expand.Next != "approve" {
		t.Fatalf("expand.next = %q want approve", expand.Next)
	}
	if approve.HumanApproval == nil || strings.TrimSpace(approve.HumanApproval.Readiness) != "plan_stub_valid" {
		t.Fatalf("approve readiness = %+v", approve.HumanApproval)
	}
}

func TestPlanCritiqueFireFromApprove(t *testing.T) {
	mgr, _, blueprintMgr, _ := testManagerWithRegistry(t)
	ctx := context.Background()
	run, err := mgr.Starts.StartHuman(ctx, "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "test request",
	})
	testutil.FailErr(t, "StartHuman", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	run, err = completePlanResearchAtDepthNone(ctx, mgr, run)
	testutil.FailErr(t, "completePlanResearchAtDepthNone", err)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	run, err = advancePlanThroughExpand(ctx, mgr, run)
	testutil.FailErr(t, "advancePlanThroughExpand", err)
	if run.CurrentPhase != "approve" {
		t.Fatalf("phase = %q want approve", run.CurrentPhase)
	}
	ui, err := mgr.Presentation.ComputeRunUI(ctx, run)
	testutil.FailErr(t, "ComputeRunUI", err)
	if ui == nil || !ui.HumanApprovalAwaiting {
		t.Fatal("expected human_approval_awaiting before critique")
	}
	if len(ui.ChoiceTransitions) != 1 || ui.ChoiceTransitions[0].ID != "critique" {
		t.Fatalf("choice_transitions = %+v", ui.ChoiceTransitions)
	}

	out, err := mgr.Phases.FireTransition(ctx, run.ID, "critique", workflowdef.TransitionActorHuman)
	testutil.FailErr(t, "FireTransition critique", err)
	if out.CurrentPhase != "review" {
		t.Fatalf("phase = %q want review", out.CurrentPhase)
	}

	// Off the approve phase the Approve chrome drops: the human_approval.*
	// vars survive the critique leave, but awaiting follows the phase shape.
	ui, err = mgr.Presentation.ComputeRunUI(ctx, out)
	testutil.FailErr(t, "ComputeRunUI in review", err)
	if ui == nil || ui.HumanApprovalAwaiting {
		t.Fatal("human_approval_awaiting must be false while the run is in review")
	}
}

func TestPlanApproveReadinessPermitsApprovalWithoutReviewSkip(t *testing.T) {
	reg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	m, err := reg.Get("plan", "1.0.1")
	testutil.FailErr(t, "Get plan", err)
	approve, ok := m.PhaseByID("approve")
	if !ok || approve.HumanApproval == nil {
		t.Fatalf("missing approve human_approval config: %+v", approve)
	}
	expr, err := boolexpr.Parse(approve.HumanApproval.Readiness)
	testutil.FailErr(t, "boolexpr.Parse readiness", err)
	idents := boolexpr.CollectIdents(expr)
	for _, ident := range idents {
		if strings.HasPrefix(ident, "phase_skipped:") {
			t.Fatalf("approve readiness must not require %q; idents=%v", ident, idents)
		}
	}

	mgr, sessStore, blueprintMgr, projectDir := testManagerWithRegistry(t)
	ctx := context.Background()
	run, err := mgr.Starts.StartHuman(ctx, "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "test request",
	})
	testutil.FailErr(t, "StartHuman", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	run, err = completePlanResearchAtDepthNone(ctx, mgr, run)
	testutil.FailErr(t, "completePlanResearchAtDepthNone", err)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	run, err = advancePlanThroughExpand(ctx, mgr, run)
	testutil.FailErr(t, "advancePlanThroughExpand", err)
	if run.CurrentPhase != "approve" {
		t.Fatalf("phase = %q want approve", run.CurrentPhase)
	}

	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	if conditions.DotPathTruthy(vars, "phase_skipped.review") {
		t.Fatal("phase_skipped.review must remain unset on direct expand -> approve")
	}
	ui, err := mgr.Presentation.ComputeRunUI(ctx, run)
	testutil.FailErr(t, "ComputeRunUI", err)
	if ui == nil || !ui.HumanApprovalAwaiting {
		t.Fatal("expected human_approval_awaiting without phase_skipped.review")
	}

	// Negative control: clearing plan content blocks readiness even if phase_skipped.review is set.
	bp, err := blueprintMgr.Get(ctx, testdbseed.DefaultProjectID, run.BlueprintPath)
	testutil.FailErr(t, "blueprintMgr.Get", err)
	_, err = blueprintMgr.Store.UpdateContent(ctx, testdbseed.DefaultProjectID, run.BlueprintPath, "# Empty\n", blueprint.ContentDigest(bp.Content))
	testutil.FailErr(t, "clear blueprint", err)
	varsWithSkip := runstate.SetHostVar(vars, "phase_skipped.review", true)
	testutil.FailErr(t, "CommitState with review skip", runstatetest.SaveVars(ctx, mgr.Store, run, projectDir, varsWithSkip))
	if _, err := syncHumanApprovalForTest(workflowCaller(t, sessStore), mgr, run.ID, projectDir); !errors.Is(err, runstate.ErrHumanApprovalNotReady) {
		t.Fatalf("SyncHumanApproval with invalid stub err = %v want ErrHumanApprovalNotReady", err)
	}

	// Restore valid stub without phase_skipped.review: approval succeeds and advances to execute.
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	testutil.FailErr(t, "CommitState without review skip", runstatetest.SaveVars(ctx, mgr.Store, run, projectDir, vars))
	approved, err := syncHumanApprovalForTest(workflowCaller(t, sessStore), mgr, run.ID, projectDir)
	testutil.FailErr(t, "SyncHumanApproval", err)
	if approved.CurrentPhase != "execute" {
		t.Fatalf("phase after approval = %q want execute", approved.CurrentPhase)
	}
}
