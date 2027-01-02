package workflow

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprint/blueprinttest"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/pkg/api"
)

type failChildStartsOnce struct {
	runstate.StartsRepository
	remaining atomic.Int32
}

func (f *failChildStartsOnce) StartChild(ctx context.Context, parent, child *api.WorkflowRun, mutation runstate.ChildStartMutation) error {
	if f.remaining.Add(-1) >= 0 {
		return errors.New("transient start child outage")
	}
	return f.StartsRepository.StartChild(ctx, parent, child, mutation)
}

func advancePlanToExecutePendingChild(
	t *testing.T,
	ctx context.Context,
	mgr *RunManager,
	sessStore *store.Repositories,
	blueprintMgr *blueprint.Manager,
	dir string,
	failStarts *failChildStartsOnce,
) *api.WorkflowRun {
	t.Helper()
	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	run, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "build feature",
	})
	testutil.FailErr(t, "start plan", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	run, err = advancePlanToApprovePhase(ctx, mgr, run)
	testutil.FailErr(t, "advance plan to approve", err)
	failStarts.remaining.Store(1)
	if _, err := syncHumanApprovalForTest(workflowCaller(t, sessStore), mgr, run.ID, dir); err == nil {
		t.Fatal("expected SyncHumanApproval to surface transient StartChild failure")
	}
	got, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload run in execute", err)
	if got.CurrentPhase != "execute" || got.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("run = (%q, %q), want (execute, running)", got.CurrentPhase, got.Status)
	}
	return got
}

func TestServeRecoveryHoldsEditedPlanRunWhileHealthyRunContinuesAndReapproves(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "boot-recovery-child-invoke.db")
	sessStore := store.NewSQL(sqlDB)
	dir := t.TempDir()
	blueprintStore := blueprinttest.NewFileStore(dir)
	blueprintMgr := blueprint.NewManager(blueprintStore)
	reg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	wfStore := testRunStore(t, sqlDB)
	mgr := NewManager(wfStore, sessStore, reg, nil)
	WireBlueprintDepsForTest(mgr, dir)
	setTestRegistry(t, mgr, blueprintMgr, conditionstest.DependenciesWithEvidence())
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	failStarts := &failChildStartsOnce{StartsRepository: mgr.Children.Starts}
	mgr.Children.Starts = failStarts

	// Two runs reach execute with StartChild failing before restart.
	run1 := advancePlanToExecutePendingChild(t, ctx, mgr, sessStore, blueprintMgr, dir, failStarts)
	run2 := advancePlanToExecutePendingChild(t, ctx, mgr, sessStore, blueprintMgr, dir, failStarts)

	// Edit run1's blueprint after approval so InheritedMatches refuses it on boot.
	bp1, err := blueprintMgr.Get(ctx, run1.ProjectID, run1.BlueprintPath)
	testutil.FailErr(t, "get run1 blueprint", err)
	edited := bp1.Content + "\nEdited after approval.\n"
	_, err = blueprintMgr.Update(ctx, run1.ProjectID, run1.BlueprintPath, &edited, nil)
	testutil.FailErr(t, "edit run1 blueprint", err)

	// Run real bootrecovery.PhaseServe registration for workflow-child-terminals.
	recovery := bootrecovery.New()
	testutil.FailErr(t, "register workflow-child-terminals", recovery.Register(bootrecovery.Entry{
		Name: "workflow-child-terminals", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
		Run: mgr.Children.RecoverOpenRuns,
	}))
	report, err := recovery.Run(ctx, bootrecovery.PhaseServe)
	testutil.FailErr(t, "serve recovery must not fail startup for one broken run", err)
	if len(report.Outcomes) != 1 || report.Outcomes[0].Err != nil {
		t.Fatalf("recovery report = %+v, want single OK outcome", report)
	}

	// Second run is whole: its implement child started and parent is paused_on_child.
	got2, err := wfStore.Runs.Get(ctx, run2.ID)
	testutil.FailErr(t, "get run2 after recovery", err)
	if got2.Status != api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("run2 status = %q, want paused_on_child", got2.Status)
	}
	child2, err := wfStore.Runs.LatestChildByParentRunID(ctx, run2.ID)
	testutil.FailErr(t, "get run2 child", err)
	if child2 == nil || child2.WorkflowID != "implement" || child2.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("run2 child = %+v, want running implement", child2)
	}

	// First run is held with its reason surfaced in PauseReason.
	got1, err := wfStore.Runs.Get(ctx, run1.ID)
	testutil.FailErr(t, "get run1 after recovery", err)
	if got1.Status != api.WorkflowRunStatusPaused {
		t.Fatalf("run1 status = %q, want paused", got1.Status)
	}
	if got1.PauseReason != PauseReasonRecoveryHeld {
		t.Fatalf("run1 pause_reason = %q, want %q", got1.PauseReason, PauseReasonRecoveryHeld)
	}

	// After a new approval of the edited blueprint, run1 stays paused until
	// explicitly resumed; Resume then advances and starts its child.
	_, err = syncHumanApprovalForTest(workflowCaller(t, sessStore), mgr, run1.ID, dir)
	testutil.FailErr(t, "re-approve run1 blueprint", err)
	got1Approved, err := wfStore.Runs.Get(ctx, run1.ID)
	testutil.FailErr(t, "get run1 after re-approval", err)
	if got1Approved.Status != api.WorkflowRunStatusPaused {
		t.Fatalf("run1 status after re-approval = %q, want paused until resumed", got1Approved.Status)
	}
	_, err = mgr.Controls.Resume(ctx, run1.ID)
	testutil.FailErr(t, "resume run1 after re-approval", err)
	got1After, err := wfStore.Runs.Get(ctx, run1.ID)
	testutil.FailErr(t, "get run1 after resume", err)
	if got1After.Status != api.WorkflowRunStatusPausedOnChild {
		t.Fatalf("run1 status after resume = %q, want paused_on_child", got1After.Status)
	}
	child1, err := wfStore.Runs.LatestChildByParentRunID(ctx, run1.ID)
	testutil.FailErr(t, "get run1 child after resume", err)
	if child1 == nil || child1.WorkflowID != "implement" || child1.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("run1 child after resume = %+v, want running implement", child1)
	}
}

func TestApprovalPreservesUserPause(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "approval-preserves-user-pause.db")
	sessStore := store.NewSQL(sqlDB)
	dir := t.TempDir()
	blueprintStore := blueprinttest.NewFileStore(dir)
	blueprintMgr := blueprint.NewManager(blueprintStore)
	reg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	wfStore := testRunStore(t, sqlDB)
	mgr := NewManager(wfStore, sessStore, reg, nil)
	WireBlueprintDepsForTest(mgr, dir)
	setTestRegistry(t, mgr, blueprintMgr, conditionstest.DependenciesWithEvidence())
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	run, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "pause before approve",
	})
	testutil.FailErr(t, "start plan", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	run, err = advancePlanToApprovePhase(ctx, mgr, run)
	testutil.FailErr(t, "advance to approve", err)

	_, err = mgr.Controls.Pause(ctx, run.ID, "user paused before approving")
	testutil.FailErr(t, "user pause", err)

	_, err = syncHumanApprovalForTest(workflowCaller(t, sessStore), mgr, run.ID, dir)
	testutil.FailErr(t, "approve while user-paused", err)
	got, err := wfStore.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get run after approval", err)
	if got.Status != api.WorkflowRunStatusPaused || got.PauseReason != "user paused before approving" {
		t.Fatalf("approval altered user pause: status=%q reason=%q", got.Status, got.PauseReason)
	}
	if child, err := wfStore.Runs.LatestChildByParentRunID(ctx, run.ID); err != nil || child != nil {
		t.Fatalf("child started while user-paused: child=%+v err=%v", child, err)
	}
}

func TestServeRecoveryHoldsBrokenEndedChildParentWhileHealthyParentResumes(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "boot-recovery-terminal-child.db")
	sessStore := store.NewSQL(sqlDB)
	dir := t.TempDir()
	blueprintStore := blueprinttest.NewFileStore(dir)
	blueprintMgr := blueprint.NewManager(blueprintStore)
	reg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	wfStore := testRunStore(t, sqlDB)
	mgr := NewManager(wfStore, sessStore, reg, nil)
	WireBlueprintDepsForTest(mgr, dir)
	setTestRegistry(t, mgr, blueprintMgr, conditionstest.DependenciesWithEvidence())
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	startPausedParentWithCompletedChild := func() (*api.WorkflowRun, *api.WorkflowRun) {
		sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		parent, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "work",
		})
		testutil.FailErr(t, "start parent", err)
		parent = completePlanIntakeT(ctx, t, mgr, parent)
		seedValidPlanContent(t, blueprintMgr, parent.BlueprintPath)
		parent, err = advancePlanToApprovePhase(ctx, mgr, parent)
		testutil.FailErr(t, "advance parent to approve", err)
		_, err = syncHumanApprovalForTest(workflowCaller(t, sessStore), mgr, parent.ID, dir)
		testutil.FailErr(t, "approve parent", err)
		child, err := wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
		testutil.FailErr(t, "get child", err)
		now := time.Now().UTC()
		child.Status = api.WorkflowRunStatusComplete
		child.CompletedAt = &now
		child.UpdatedAt = now
		testutil.FailErr(t, "mark child complete without resuming parent", runstatetest.Save(ctx, wfStore, child))
		return parent, child
	}

	parent1, _ := startPausedParentWithCompletedChild()
	parent2, _ := startPausedParentWithCompletedChild()

	// Point parent1 at an unavailable workflow version so ReconcileRun fails on parent1 only.
	_, err = sqlDB.ExecContext(ctx, `UPDATE workflow_runs SET workflow_id = 'missing-flow', workflow_version = '9.9.9' WHERE id = ?`, parent1.ID)
	testutil.FailErr(t, "invalidate parent1 workflow definition", err)

	recovery := bootrecovery.New()
	testutil.FailErr(t, "register workflow-child-terminals", recovery.Register(bootrecovery.Entry{
		Name: "workflow-child-terminals", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
		Run: mgr.Children.RecoverOpenRuns,
	}))
	report, err := recovery.Run(ctx, bootrecovery.PhaseServe)
	testutil.FailErr(t, "serve recovery must not fail startup for broken parent1", err)
	if len(report.Outcomes) != 1 || report.Outcomes[0].Err != nil {
		t.Fatalf("recovery report = %+v", report)
	}

	// Healthy parent2 resumed and advanced past execute.
	got2, err := wfStore.Runs.Get(ctx, parent2.ID)
	testutil.FailErr(t, "get parent2 after recovery", err)
	if got2.Status == api.WorkflowRunStatusPausedOnChild || got2.CurrentPhase == "execute" {
		t.Fatalf("parent2 did not resume/advance: phase=%q status=%q", got2.CurrentPhase, got2.Status)
	}

	// Broken parent1 was held with its error reason instead of blocking startup.
	got1, err := wfStore.Runs.Get(ctx, parent1.ID)
	testutil.FailErr(t, "get parent1 after recovery", err)
	if got1.Status != api.WorkflowRunStatusPaused || got1.PauseReason != PauseReasonRecoveryHeld {
		t.Fatalf("parent1 after recovery = status:%q reason:%q, want paused with %q", got1.Status, got1.PauseReason, PauseReasonRecoveryHeld)
	}
}

type failScaffoldVarsRuns struct {
	runstate.RunsRepository
	failID string
	err    error
}

func (f *failScaffoldVarsRuns) GetScaffoldVars(ctx context.Context, workflowRunID string) (map[string]any, error) {
	if workflowRunID == f.failID {
		return nil, f.err
	}
	return f.RunsRepository.GetScaffoldVars(ctx, workflowRunID)
}

func TestInvokeChildFailsBeforeStoringOnParentVarsReadError(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "invoke-child-parent-vars-err.db")
	sessStore := store.NewSQL(sqlDB)
	dir := t.TempDir()
	blueprintStore := blueprinttest.NewFileStore(dir)
	blueprintMgr := blueprint.NewManager(blueprintStore)
	reg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	wfStore := testRunStore(t, sqlDB)
	mgr := NewManager(wfStore, sessStore, reg, nil)
	WireBlueprintDepsForTest(mgr, dir)
	setTestRegistry(t, mgr, blueprintMgr, conditionstest.DependenciesWithEvidence())
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	parent, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "real user request",
	})
	testutil.FailErr(t, "start plan", err)
	parent = completePlanIntakeT(ctx, t, mgr, parent)
	seedValidPlanContent(t, blueprintMgr, parent.BlueprintPath)
	parent, err = advancePlanToApprovePhase(ctx, mgr, parent)
	testutil.FailErr(t, "advance to approve", err)

	readErr := errors.New("parent vars store unreadable")
	mgr.Children.Runs = &failScaffoldVarsRuns{RunsRepository: mgr.Children.Runs, failID: parent.ID, err: readErr}

	_, err = mgr.Children.InvokeChild(ctx, parent.ID, workflowdef.InvokeWorkflowSpec{
		WorkflowID: "implement", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
	})
	if !errors.Is(err, readErr) {
		t.Fatalf("InvokeChild err = %v, want %v", err, readErr)
	}
	child, err := wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "check no child stored", err)
	if child != nil {
		t.Fatalf("child stored despite parent vars read error: %+v", child)
	}
}

func TestRecoveryHoldPreservesSavedVarsWhenVarsReadFails(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "recovery-hold-vars-preserve.db")
	sessStore := store.NewSQL(sqlDB)
	dir := t.TempDir()
	blueprintStore := blueprinttest.NewFileStore(dir)
	blueprintMgr := blueprint.NewManager(blueprintStore)
	reg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	wfStore := testRunStore(t, sqlDB)
	mgr := NewManager(wfStore, sessStore, reg, nil)
	WireBlueprintDepsForTest(mgr, dir)
	setTestRegistry(t, mgr, blueprintMgr, conditionstest.DependenciesWithEvidence())
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	run, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "preserve saved values",
	})
	testutil.FailErr(t, "start plan", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	run, err = advancePlanToApprovePhase(ctx, mgr, run)
	testutil.FailErr(t, "advance to approve", err)

	var varsBefore string
	testutil.FailErr(t, "read vars_json before recovery", sqlDB.QueryRowContext(ctx, `SELECT vars_json FROM workflow_runs WHERE id = ?`, run.ID).Scan(&varsBefore))
	if varsBefore == "" || varsBefore == "{}" {
		t.Fatalf("expected non-empty saved vars_json before recovery, got %q", varsBefore)
	}

	origRuns := mgr.Children.Runs
	readErr := errors.New("transient vars_json read outage")
	mgr.Children.Runs = &failScaffoldVarsRuns{RunsRepository: origRuns, failID: run.ID, err: readErr}

	recovery := bootrecovery.New()
	testutil.FailErr(t, "register workflow-child-terminals", recovery.Register(bootrecovery.Entry{
		Name: "workflow-child-terminals", Kind: bootrecovery.KindReconcile, Phase: bootrecovery.PhaseServe,
		Run: mgr.Children.RecoverOpenRuns,
	}))
	report, err := recovery.Run(ctx, bootrecovery.PhaseServe)
	testutil.FailErr(t, "serve recovery must not fail startup", err)
	if len(report.Outcomes) != 1 || report.Outcomes[0].Err != nil {
		t.Fatalf("recovery report = %+v, want OK", report)
	}

	got, err := wfStore.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get held run", err)
	if got.Status != api.WorkflowRunStatusPaused || got.PauseReason != PauseReasonRecoveryHeld {
		t.Fatalf("held run = (%q, %q), want paused with %q", got.Status, got.PauseReason, PauseReasonRecoveryHeld)
	}

	var varsAfter string
	testutil.FailErr(t, "read vars_json after recovery hold", sqlDB.QueryRowContext(ctx, `SELECT vars_json FROM workflow_runs WHERE id = ?`, run.ID).Scan(&varsAfter))
	if varsAfter != varsBefore {
		t.Fatalf("recovery hold modified vars_json:\n got: %s\nwant: %s", varsAfter, varsBefore)
	}

	// Restore readable storage; run resumes and continues with its saved values intact.
	mgr.Children.Runs = origRuns
	resumed, err := mgr.Controls.Resume(ctx, run.ID)
	testutil.FailErr(t, "resume held run", err)
	if resumed.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("resumed status = %q, want running", resumed.Status)
	}
	varsResumed, err := wfStore.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "get scaffold vars after resume", err)
	if reqState, ok := runstate.RequestStateFromVars(varsResumed); !ok || reqState.Text != "preserve saved values" {
		t.Fatalf("saved request lost after recovery hold: ok=%v req=%+v", ok, reqState)
	}
}

func TestInvokeChildLeavesEmptyRequestPending(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "invoke-child-empty-request.db")
	sessStore := store.NewSQL(sqlDB)
	dir := t.TempDir()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	parentManifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "parent-no-req",
		Version: "1.0.0",
		Name:    "Parent No Request",
		Phases:  []string{"work", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", ActivityLabel: "Work", Next: "done"},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})
	childManifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "child-needs-req",
		Version: "1.0.0",
		Name:    "Child Needs Request",
		Request: &workflowdef.ManifestRequest{Question: "What should I do?"},
		Phases:  []string{"work", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", ActivityLabel: "Work", Next: "done"},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})
	reg := workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		workflowdef.ManifestKey(parentManifest.ID, parentManifest.Version): parentManifest,
		workflowdef.ManifestKey(childManifest.ID, childManifest.Version):   childManifest,
	})
	wfStore := testRunStore(t, sqlDB)
	mgr := NewManager(wfStore, sessStore, reg, nil)
	WireBlueprintDepsForTest(mgr, dir)
	setTestRegistry(t, mgr, nil, conditionstest.DependenciesWithEvidence())

	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	parent, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "parent-no-req", WorkflowVersion: "1.0.0",
	})
	testutil.FailErr(t, "start parent", err)

	child, err := mgr.Children.InvokeChild(ctx, parent.ID, workflowdef.InvokeWorkflowSpec{
		WorkflowID: "child-needs-req", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
	})
	testutil.FailErr(t, "invoke child with empty request", err)
	childVars, err := wfStore.Runs.GetScaffoldVars(ctx, child.ID)
	testutil.FailErr(t, "get child vars", err)
	reqState, ok := runstate.RequestStateFromVars(childVars)
	if ok || reqState.Status != runstate.RequestStatusPending || reqState.Text != "" {
		t.Fatalf("child request state = (%v, %+v), want pending empty request", ok, reqState)
	}
}

func TestResumeHeldParentReconcilesTerminalChildWithoutReinvoking(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "resume-held-parent-terminal-child.db")
	sessStore := store.NewSQL(sqlDB)
	dir := t.TempDir()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	parentManifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "parent-child-reconcile",
		Version: "1.0.0",
		Name:    "Parent Child Reconcile",
		Phases:  []string{"execute", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "execute",
				ActivityLabel: "Execute",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-fails",
					Version:    "1.0.0",
					Blueprint:  workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})
	childManifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "child-fails",
		Version: "1.0.0",
		Name:    "Child Fails",
		Phases:  []string{"work", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", ActivityLabel: "Work", Next: "done"},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})

	wfStore := testRunStore(t, sqlDB)
	reg := workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		"parent-child-reconcile@1.0.0": parentManifest,
		"child-fails@1.0.0":            childManifest,
	})
	mgr := NewManager(wfStore, sessStore, reg, nil)
	condReg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	mgr.SetConditionRegistry(condReg)

	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	parent, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "parent-child-reconcile", WorkflowVersion: "1.0.0", Request: "run child once",
	})
	testutil.FailErr(t, "start parent", err)

	firstChild, err := wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get first child", err)
	if firstChild == nil {
		t.Fatal("expected initial child run to be started on execute entry")
	}

	// Child fails; simulate recovery holding the parent before child_run.status could be written.
	_, err = mgr.Controls.Fail(ctx, firstChild.ID, api.WorkflowFailure{Code: "test_fail", Message: "boom"})
	testutil.FailErr(t, "fail child", err)
	parent, err = wfStore.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload parent", err)
	parent.Status = api.WorkflowRunStatusPaused
	parent.PauseReason = "transient recovery error"
	testutil.FailErr(t, "hold parent", runstatetest.Save(ctx, wfStore, parent))
	// Keep child_run.id from StartChild and clear only child_run.status as if
	// RecoverOpenRuns failed before recording the child's terminal status.
	vars, err := wfStore.Runs.GetScaffoldVars(ctx, parent.ID)
	testutil.FailErr(t, "get parent vars", err)
	delete(vars, "child_run")
	vars = SetChildRunIDVar(vars, firstChild.ID)
	err = runstatetest.SaveVars(ctx, wfStore, parent, "", vars)
	testutil.FailErr(t, "set child_run.id without status", err)

	resumed, err := mgr.Controls.Resume(ctx, parent.ID)
	testutil.FailErr(t, "resume held parent", err)
	if resumed.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("resumed parent status = %q, want running", resumed.Status)
	}

	latestChild, err := wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get latest child after resume", err)
	if latestChild == nil || latestChild.ID != firstChild.ID {
		t.Fatalf("Resume started a second child unasked: got %+v, want original %s", latestChild, firstChild.ID)
	}
	varsAfter, err := wfStore.Runs.GetScaffoldVars(ctx, parent.ID)
	testutil.FailErr(t, "get parent vars after resume", err)
	if status, _ := runstate.DotPathString(varsAfter, "child_run.status"); status != string(api.WorkflowRunStatusFailed) {
		t.Fatalf("child_run.status after resume = %q, want %q", status, api.WorkflowRunStatusFailed)
	}
}
