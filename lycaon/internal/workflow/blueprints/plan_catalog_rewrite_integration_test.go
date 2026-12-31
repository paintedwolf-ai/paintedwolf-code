//go:build integration

package blueprints_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprint/blueprinttest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflow "github.com/lycaon/lycaon/internal/workflow"
	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/workflowtest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPlanCatalogHappyPathReachesExecutionSubroutine(t *testing.T) {
	mgr, repositories, blueprintMgr, projectDir := testManagerWithRegistry(t)
	setTestRegistry(t, mgr, blueprintMgr, conditionstest.DependenciesWithEvidence())
	ctx := context.Background()

	run, err := startRun(ctx, mgr, "sess-1", "plan", "1.0.1")
	testutil.FailErr(t, "startRun", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	run, err = completePlanResearchAtDepthNone(ctx, mgr, run)
	testutil.FailErr(t, "complete research at depth none", err)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	run, err = advancePlanThroughExpand(ctx, mgr, run)
	testutil.FailErr(t, "advance expand", err)
	run, err = completePlanReviewAtDepthNone(ctx, mgr, run)
	testutil.FailErr(t, "skip review", err)
	content, _ := workflowblueprintfiles.ResolveContent(ctx, run, projectDir, run.BlueprintPath)
	run, err = mgr.Approvals.SyncHumanApproval(workflowCaller(t, repositories), run.ID, projectDir, workflowdef.HashBlueprintContent(content))
	testutil.FailErr(t, "SyncHumanApproval", err)
	if run.CurrentPhase != "execute" {
		t.Fatalf("phase = %q want execute after approval", run.CurrentPhase)
	}
	if run.Status != api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("status = %q want paused_on_child", run.Status)
	}
	child, err := mgr.Store.Runs.ActiveBySession(ctx, "sess-1")
	testutil.FailErr(t, "ActiveBySession", err)
	if child == nil || child.WorkflowID != "implement" {
		t.Fatalf("child = %+v want implement leaf", child)
	}
}

func TestPlanResearchDepthNoneReachesExecutionSubroutine(t *testing.T) {
	ctx := context.Background()
	sqlDB := testdbfixture.Open(t, "plan-execute.db")

	sessStore := store.NewSQL(sqlDB)
	dir := t.TempDir()
	blueprintStore := blueprinttest.NewFileStore(dir)
	blueprintMgr := blueprint.NewManager(blueprintStore)
	reg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	mgr := workflow.NewManager(testRunStore(t, sqlDB), sessStore, reg, nil)
	workflowtest.WireBlueprintDeps(mgr, dir)
	setTestRegistry(t, mgr, blueprintMgr, conditionstest.DependenciesWithEvidence())

	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)
	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create session", err)

	parent, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "test request"})
	testutil.FailErr(t, "Start plan", err)
	parent = completePlanIntakeT(ctx, t, mgr, parent)
	parent, err = completePlanResearchAtDepthNone(ctx, mgr, parent)
	testutil.FailErr(t, "complete research at depth none", err)
	if parent.CurrentPhase != "expand" {
		t.Fatalf("phase after research depth none = %q want expand", parent.CurrentPhase)
	}
	seedValidPlanContent(t, blueprintMgr, parent.BlueprintPath)
	parent, err = mgr.Phases.TryAutoAdvanceThroughCommittedGates(ctx, parent.ID, 8)
	testutil.FailErr(t, "auto-advance plan to approve", err)
	if parent.CurrentPhase != "approve" {
		t.Fatalf("phase = %q want approve before human approval", parent.CurrentPhase)
	}
	parentContent, _ := workflowblueprintfiles.ResolveContent(ctx, parent, dir, parent.BlueprintPath)
	parent, err = mgr.Approvals.SyncHumanApproval(workflowCaller(t, sessStore), parent.ID, dir, workflowdef.HashBlueprintContent(parentContent))
	testutil.FailErr(t, "SyncHumanApproval", err)
	if parent.CurrentPhase != "execute" {
		t.Fatalf("phase = %q want execute", parent.CurrentPhase)
	}
	if parent.Status != api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("status = %q want paused_on_child", parent.Status)
	}
}

func TestPlanManifestHasNoImplementWorkflowReadyOnExecute(t *testing.T) {
	raw, _, err := workflowdef.LoadPackManifestsForCatalog(nil)
	testutil.FailErr(t, "loadCatalogManifestsWithSources", err)
	planManifest, ok := raw[workflowdef.ManifestKey("plan", "1.0.1")]
	if !ok {
		t.Fatal("missing plan manifest")
	}
	foundExecute := false
	for _, p := range planManifest.PhaseDefs {
		if p.ID != "execute" && p.ID != "build" {
			continue
		}
		foundExecute = true
		if p.EntryWhen == "implement_workflow_ready" {
			t.Fatalf("%s phase must not use implement_workflow_ready entry_when", p.ID)
		}
	}
	if !foundExecute {
		t.Fatalf("plan@1.0.1 missing execute/build phase in %+v", planManifest.Phases)
	}
}
