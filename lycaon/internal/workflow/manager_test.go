package workflow

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprint/blueprinttest"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowinputs "github.com/lycaon/lycaon/internal/workflow/inputs"
	workflowlifecycle "github.com/lycaon/lycaon/internal/workflow/lifecycle"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// testRunStore wires the authorization recorder required for blueprint approvals.
func testRunStore(t *testing.T, sqlDB db.Handle) *runstate.Repository {
	t.Helper()
	s := workflowpersistence.New(sqlDB)
	s.Transactions.SetAuthzRecorder(authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(sqlDB)}})
	return s
}

func testManager(t *testing.T) (*RunManager, *store.Repositories, *blueprint.Manager, string) {
	t.Helper()
	projectDir := t.TempDir()
	sqlDB := testdbfixture.Open(t, "store.db")

	testdbseed.InsertSessionWithRoot(t, sqlDB, "sess-1", testdbseed.DefaultProjectID, projectDir)

	sessStore := store.NewSQL(sqlDB)
	manifestRegistry, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs failed", err)
	blueprintStore := blueprinttest.NewFileStore(projectDir)
	blueprintMgr := blueprint.NewManager(blueprintStore)
	blueprintMgr.Approvals = blueprint.NewApprovalStore(sqlDB, authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(sqlDB)}})
	mgr := NewManager(testRunStore(t, sqlDB), sessStore, manifestRegistry, nil)
	mgr.Blueprints.Scaffold.Store = workflowpersistence.NewSessionScaffoldSQLStore(sqlDB)
	blueprintMgr.AfterRetarget = mgr.Blueprints.RebindBlueprintPath
	mgr.Blueprints.Creator = blueprint.WorkflowBlueprintCreator{Manager: blueprintMgr}
	mgr.Blueprints.Getter = blueprintMgr
	mgr.Presentation.BlueprintGetter = blueprintMgr
	mgr.Approvals.Getter = blueprintMgr
	testManagerDBs.Store(mgr, sqlDB)
	t.Cleanup(func() { testManagerDBs.Delete(mgr) })
	return mgr, sessStore, blueprintMgr, projectDir
}

var testManagerDBs sync.Map

func seedStageWorkers(t *testing.T, mgr *RunManager, runID string, stages ...string) map[string][]string {
	t.Helper()
	raw, ok := testManagerDBs.Load(mgr)
	if !ok {
		t.Fatalf("no test DB registered for manager")
	}
	sqlDB := raw.(db.Handle)
	out := make(map[string][]string, len(stages))
	for _, stage := range stages {
		wid := "w-" + runID + "-" + stage
		_, err := sqlDB.ExecContext(t.Context(), `INSERT OR IGNORE INTO workers (id, project_id, session_id, name, agent_type, scope_mode, workflow_run_id, operation_id, created_at, updated_at) SELECT ?, project_id, session_id, ?, 'implementer', 'read', id, ?, created_at, updated_at FROM workflow_runs WHERE id = ?`, wid, wid, "op-"+wid, runID)
		testutil.FailErr(t, "seed stage worker "+stage, err)
		out[stage] = []string{wid}
	}
	return out
}

func seedValidPlanContent(t *testing.T, blueprintMgr *blueprint.Manager, blueprintPath string) {
	t.Helper()
	if blueprintMgr == nil || blueprintPath == "" {
		t.Fatal("blueprint manager and blueprint path required")
	}
	ctx := context.Background()
	bp, err := blueprintMgr.Get(ctx, testdbseed.DefaultProjectID, blueprintPath)
	testutil.FailErr(t, "blueprintMgr.Get", err)
	content := conditionstest.PlanWithTasks
	if _, err := blueprintMgr.Store.UpdateContent(ctx, testdbseed.DefaultProjectID, blueprintPath, content, blueprint.ContentDigest(bp.Content)); err != nil {
		testutil.FailErr(t, "seed blueprint content", err)
	}
}

func registryDepsForTests(mgr *RunManager, blueprintMgr *blueprint.Manager, base conditions.RegistryDeps) conditions.RegistryDeps {
	if blueprintMgr != nil {
		base.BlueprintContent = func(_ context.Context, projectDir, relPath string) (string, error) {
			return workflowblueprintfiles.ReadBlueprintFile(projectDir, relPath)
		}
	}
	if base.ChildRunStatus == nil && mgr != nil && mgr.Store != nil {
		store := mgr.Store
		base.ChildRunStatus = func(ctx context.Context, childRunID string) (string, error) {
			child, err := store.Runs.Get(ctx, childRunID)
			if errors.Is(err, runstate.ErrNotFound) || child == nil || !child.Status.IsTerminal() {
				return "", nil
			}
			if err != nil {
				return "", err
			}
			return string(child.Status), nil
		}
	}
	return base
}

func setTestRegistry(t *testing.T, mgr *RunManager, blueprintMgr *blueprint.Manager, base conditions.RegistryDeps) {
	t.Helper()
	reg, err := conditions.NewDefaultRegistry(registryDepsForTests(mgr, blueprintMgr, base))
	testutil.FailErr(t, "conditions.NewDefaultRegistry failed", err)
	mgr.SetConditionRegistry(reg)
}

func testManagerWithRegistry(t *testing.T) (*RunManager, *store.Repositories, *blueprint.Manager, string) {
	t.Helper()
	mgr, store, blueprintMgr, projectDir := testManager(t)
	setTestRegistry(t, mgr, blueprintMgr, conditionstest.Dependencies())
	return mgr, store, blueprintMgr, projectDir
}

func workflowCaller(t testing.TB, repositories *store.Repositories) context.Context {
	t.Helper()
	owner, err := repositories.People.HostOwner(context.Background())
	testutil.FailErr(t, "host owner", err)
	return people.WithCaller(context.Background(), owner)
}

func TestRunManagerLifecycle(t *testing.T) {
	mgr, _, blueprintMgr, _ := testManagerWithRegistry(t)
	ctx := context.Background()
	run, err := startRun(ctx, mgr, "sess-1", "plan", "1.0.1")
	testutil.FailErr(t, "startRun failed", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	if run.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("status = %q", run.Status)
	}
	if run.CurrentPhase != "research" {
		t.Fatalf("phase = %q want research", run.CurrentPhase)
	}

	run, err = mgr.Controls.Pause(ctx, run.ID, "hold")
	testutil.FailErr(t, "mgr.Pause failed", err)
	if run.Status != api.WorkflowRunStatusPaused {
		t.Fatalf("status = %q", run.Status)
	}

	run, err = mgr.Controls.Pause(ctx, run.ID, "again")
	testutil.FailErr(t, "mgr.Pause failed", err)
	if run.Status != api.WorkflowRunStatusPaused {
		t.Fatalf("idempotent pause status = %q", run.Status)
	}

	if err := mgr.Policy.AssertRunnable(ctx, run.ID); err == nil {
		t.Fatal("expected paused run to be not runnable")
	}

	run, err = mgr.Controls.Resume(ctx, run.ID)
	testutil.FailErr(t, "mgr.Resume failed", err)
	if run.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("status = %q", run.Status)
	}

	run, err = completePlanResearchAtDepthNone(ctx, mgr, run)
	testutil.FailErr(t, "completePlanResearchAtDepthNone", err)
	if run.CurrentPhase != "expand" {
		t.Fatalf("phase after research_depth=none = %q want expand", run.CurrentPhase)
	}

	run, err = mgr.Controls.Cancel(ctx, run.ID, "done")
	testutil.FailErr(t, "mgr.Cancel failed", err)
	if run.Status != api.WorkflowRunStatusCanceled {
		t.Fatalf("status = %q", run.Status)
	}
	// The response timestamp matches the committed run.
	if run.UpdatedAt.IsZero() {
		t.Fatal("Cancel response: updated_at is zero — store assignment did not propagate to caller")
	}
	if run.CompletedAt != nil && run.UpdatedAt.Before(*run.CompletedAt) {
		t.Fatalf("updated_at %s precedes completed_at %s — caller saw stale value", run.UpdatedAt, *run.CompletedAt)
	}

	// A second cancel call returns the existing canceled run unchanged.
	prevUpdated := run.UpdatedAt
	again, err := mgr.Controls.Cancel(ctx, run.ID, "done")
	testutil.FailErr(t, "mgr.Cancel failed", err)
	if !again.UpdatedAt.Equal(prevUpdated) {
		t.Fatalf("idempotent cancel bumped updated_at: was %s now %s", prevUpdated, again.UpdatedAt)
	}
}

func TestForgetSessionReleasesStartAndAskUserGuards(t *testing.T) {
	m := &RunManager{Starts: &workflowlifecycle.Admission{}, Asks: &workflowinputs.Asks{Cards: &workflowinputs.Cards{}}}
	startGuard := m.Starts.Guard("sess-1")
	askGuard := m.Asks.Guard("sess-1")
	if startGuard != m.Starts.Guard("sess-1") {
		t.Fatal("expected a start guard to exist before ForgetSession")
	}
	if askGuard != m.Asks.Guard("sess-1") {
		t.Fatal("expected an ask-user guard to exist before ForgetSession")
	}
	m.ForgetSession("sess-1")
	if startGuard == m.Starts.Guard("sess-1") {
		t.Fatal("startGuards entry survived ForgetSession")
	}
	if askGuard == m.Asks.Guard("sess-1") {
		t.Fatal("askUserGuards entry survived ForgetSession")
	}
}

func TestStartRejectsDuplicateActiveRun(t *testing.T) {
	mgr, sessionID, _ := testWorkflowManager(t)
	ctx := context.Background()
	if _, err := mgr.Starts.StartHuman(ctx, sessionID, api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1",
	}); err != nil {
		testutil.FailErr(t, "StartHuman", err)
	}
	if _, err := mgr.Ambient.StartAmbient(ctx, sessionID, "plan", "1.0.1"); !errors.Is(err, runstate.ErrActiveRunExists) {
		t.Fatalf("err = %v", err)
	}
}

func TestAdvanceWhilePaused(t *testing.T) {
	mgr, _, blueprintMgr, _ := testManagerWithRegistry(t)
	ctx := context.Background()
	run, err := startRun(ctx, mgr, "sess-1", "plan", "1.0.1")
	testutil.FailErr(t, "startRun failed", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	if _, err := mgr.Controls.Pause(ctx, run.ID, "review"); err != nil {
		testutil.FailErr(t, "mgr.Pause failed", err)
	}
	run, err = mgr.Phases.Advance(ctx, run.ID)
	testutil.FailErr(t, "mgr.Phases.Advance failed", err)
	if run.CurrentPhase != "expand" {
		t.Fatalf("phase = %q", run.CurrentPhase)
	}
	if run.Status != api.WorkflowRunStatusPaused {
		t.Fatalf("advance should not resume: status = %q", run.Status)
	}
}

func TestCompleteOnFinalAdvance(t *testing.T) {
	mgr, repositories, blueprintMgr, projectDir := testManagerWithRegistry(t)
	setTestRegistry(t, mgr, blueprintMgr, conditionstest.DependenciesWithEvidence())
	ctx := workflowCaller(t, repositories)
	run, err := startRun(ctx, mgr, "sess-1", "plan", "1.0.1")
	testutil.FailErr(t, "startRun failed", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	run, err = advancePlanToApprovePhase(ctx, mgr, run)
	testutil.FailErr(t, "advancePlanToApprovePhase", err)
	run, err = syncHumanApprovalForTest(ctx, mgr, run.ID, projectDir)
	testutil.FailErr(t, "SyncHumanApproval", err)
	if run.CurrentPhase != "execute" {
		t.Fatalf("phase = %q want execute", run.CurrentPhase)
	}
	child, err := mgr.Store.Runs.ActiveBySession(ctx, "sess-1")
	testutil.FailErr(t, "ActiveBySession", err)
	if child == nil {
		t.Fatal("expected implement child")
	}
	TerminalChildRunForTest(ctx, t, mgr, child.ID)
	run, err = mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get parent", err)
	if run.Status != api.WorkflowRunStatusComplete {
		t.Fatalf("status = %q", run.Status)
	}
	if run.CompletedAt == nil {
		t.Fatal("expected completed_at")
	}
}
