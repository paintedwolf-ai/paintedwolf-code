package orchestration_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/workflow/workflowtest"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/testutil/workertopologytest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workertopology"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type spyWorkflowRuns struct {
	inner           *workflow.RunManager
	afterMark       func(ctx context.Context, runID, stage, output string)
	failNextAdvance error
	recordCalls     int
	refused         func()
}

func (s *spyWorkflowRuns) RecordTopologyStages(ctx context.Context, runID string, outputs map[string]string, workerIDs map[string][]string, designForkCriterion string) error {
	s.recordCalls++
	if err := s.inner.Phases.RecordTopologyStages(ctx, runID, outputs, workerIDs, designForkCriterion); err != nil {
		return err
	}
	if s.afterMark != nil {
		for stage, output := range outputs {
			s.afterMark(ctx, runID, stage, output)
		}
	}
	return nil
}

func (s *spyWorkflowRuns) TryAutoAdvanceWithEntry(ctx context.Context, runID string) (*api.WorkflowRun, int64, error) {
	if s.failNextAdvance != nil {
		err := s.failNextAdvance
		s.failNextAdvance = nil
		return nil, 0, err
	}
	return s.inner.Phases.TryAutoAdvanceWithEntry(ctx, runID)
}

func (s *spyWorkflowRuns) AssertRunnable(ctx context.Context, runID string) error {
	err := s.inner.Policy.AssertRunnable(ctx, runID)
	if err != nil && s.refused != nil {
		s.refused()
	}
	return err
}

func (s *spyWorkflowRuns) AssertWorkerTask(ctx context.Context, task *api.WorkerTask) error {
	return s.inner.Fanout.AssertWorkerTask(ctx, task)
}

func newWorkflowOrchestrator(t *testing.T, rec *recordingWorkers, spy *spyWorkflowRuns) (*orchestration.OrchestratorImpl, *workflow.RunManager, *session.Host, *workerrecords.Store, *db.Store, string) {
	t.Helper()
	mockCfg, err := llm.LoadMockConfig()
	testutil.FailErr(t, "llm.LoadMockConfig failed", err)

	sqlDB := testdbfixture.Open(t, "wf.db")

	sessStore := store.NewSQL(sqlDB)
	sessMgr := session.NewHost(sessStore, session.Models{Client: llm.NewMockProvider(mockCfg), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	records := workerrecords.New(sqlDB)
	services := worker.NewSQLServices(sqlDB, 10)
	queue, tasks := services.Queue, services.Tasks

	manifests, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "workflow.RegistryFromDirs failed", err)
	runStore := workflowpersistence.New(sqlDB)
	runStore.Transactions.SetAuthzRecorder(authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(sqlDB)}})
	wfMgr := workflow.NewManager(runStore, sessStore, manifests, nil)
	projectDir := t.TempDir()
	blueprintMgr := workflowtest.WireBlueprintDeps(wfMgr, projectDir)
	blueprintMgr.Approvals = blueprint.NewApprovalStore(sqlDB, authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(sqlDB)}})
	deps := conditionstest.Dependencies()
	deps.BlueprintContent = func(_ context.Context, projectDir, relPath string) (string, error) {
		return workflowblueprintfiles.ReadBlueprintFile(projectDir, relPath)
	}
	reg, err := conditions.NewDefaultRegistry(deps)
	testutil.FailErr(t, "conditions.NewDefaultRegistry failed", err)
	wfMgr.SetConditionRegistry(reg)

	if spy == nil {
		spy = &spyWorkflowRuns{inner: wfMgr}
	} else {
		spy.inner = wfMgr
	}
	queue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: spy, Tasks: spy})

	topoRuntime := workertopology.New(records, queue, tasks)
	if rec == nil {
		rec = &recordingWorkers{TopologyWorkers: topoRuntime, order: make([]string, 0, 8)}
	} else {
		rec.TopologyWorkers = topoRuntime
	}

	rec.dispatchAndSettle = func(ctx context.Context, batchID, unitID string, result api.WorkerResult) (*orchestration.TopologyUnit, error) {
		return workertopologytest.DispatchAndSettle(ctx, topoRuntime, queue, tasks, batchID, unitID, result)
	}

	regAgents := loadAgentRegistryFromConfig(t)
	stock := extpackstest.StockCatalog(t)
	orch := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
		Workers:   rec,
		Agents:    regAgents,
		Workflows: &orchestration.WorkflowRunLifecycle{Runs: wfMgr.Store.Runs, Starts: wfMgr.Starts, Controls: wfMgr.Controls, Policy: wfMgr.Policy, Topology: spy},
		Catalog:   func() (*extpacks.EffectiveCatalog, error) { return stock, nil },
	})
	return orch, wfMgr, sessMgr, records, sqlDB, projectDir
}

func createOrchestrateSession(t *testing.T, sqlDB *db.Store, dir string) *api.Session {
	t.Helper()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)
	sess, err := store.NewSQL(sqlDB).Sessions.Create(context.Background(), api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureOrchestrate}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "sessMgr.CreateForProject failed", err)
	return sess
}

func runBugbashToExpand(
	t *testing.T,
	ctx context.Context,
	orch *orchestration.OrchestratorImpl,
	wfMgr *workflow.RunManager,
	sess *api.Session,
	dir string,
) *orchestration.RunResult {
	t.Helper()
	result, err := orch.Run(ctx, orchestration.RunRequest{
		SessionID:       sess.ID,
		WorkflowID:      "bugbash",
		WorkflowVersion: "1.1.1",
		Input:           map[string]any{"project_dir": dir, "project_id": testdbseed.DefaultProjectID},
	})
	testutil.FailErr(t, "orch.Run failed", err)
	run, err := wfMgr.Store.Runs.ActiveBySession(ctx, sess.ID)
	testutil.FailErr(t, "wfMgr.GetActive failed", err)
	if run == nil || run.CurrentPhase != "expand" {
		t.Fatalf("run after topology = %+v want expand", run)
	}
	return result
}

func TestOrchestratorRunCreatesWorkflowRun(t *testing.T) {
	ctx := context.Background()
	rec := &recordingWorkers{order: make([]string, 0, 8)}
	orch, wfMgr, _, records, sqlDB, dir := newWorkflowOrchestrator(t, rec, nil)
	sess := createOrchestrateSession(t, sqlDB, dir)

	result := runBugbashToExpand(t, ctx, orch, wfMgr, sess, dir)

	active, err := wfMgr.Store.Runs.ActiveBySession(ctx, sess.ID)
	testutil.FailErr(t, "wfMgr.GetActive failed", err)
	if active == nil {
		t.Fatal("expected active workflow run")
	}

	workers, err := records.ByWorkflowRun(ctx, active.ID)
	testutil.FailErr(t, "records.ByWorkflowRun failed", err)
	if len(workers) != 4 {
		t.Fatalf("bound workers = %d want 4", len(workers))
	}
	for _, w := range workers {
		if w.WorkflowRunID != active.ID || w.WorkflowWorkID == "" {
			t.Fatalf("worker binding = %+v", w)
		}
	}
	if result == nil || len(result.StageOutputs) != 4 {
		t.Fatalf("stage outputs = %d", len(result.StageOutputs))
	}
}

func TestOrchestratorFailureSettlesWorkflowRun(t *testing.T) {
	ctx := t.Context()
	rec := &recordingWorkers{order: make([]string, 0, 8), failStage: "hunt_edges"}
	spy := &spyWorkflowRuns{}
	orch, wfMgr, _, _, sqlDB, dir := newWorkflowOrchestrator(t, rec, spy)
	sess := createOrchestrateSession(t, sqlDB, dir)

	_, err := orch.Run(ctx, orchestration.RunRequest{
		SessionID: sess.ID, WorkflowID: "bugbash", WorkflowVersion: "1.1.1",
		Input: map[string]any{"project_dir": dir, "project_id": testdbseed.DefaultProjectID},
	})
	if err == nil {
		t.Fatal("expected topology failure")
	}
	runs, err := wfMgr.Store.Runs.ListBySession(ctx, sess.ID, 10, nil)
	testutil.FailErr(t, "list workflow runs", err)
	if len(runs) != 1 || runs[0].Status != api.WorkflowRunStatusFailed {
		t.Fatalf("runs = %+v", runs)
	}
	if runs[0].Failure == nil || runs[0].Failure.Code != "TOPOLOGY_STAGE_FAILED" || runs[0].Failure.Stage != "hunt_edges" {
		t.Fatalf("workflow failure = %+v", runs[0].Failure)
	}
}

func TestOrchestratorMarkStageOnPipelineComplete(t *testing.T) {
	ctx := context.Background()
	rec := &recordingWorkers{order: make([]string, 0, 2)}
	spy := &spyWorkflowRuns{}
	orch, wfMgr, _, _, sqlDB, dir := newWorkflowOrchestrator(t, rec, spy)
	sess := createOrchestrateSession(t, sqlDB, dir)

	wfRun, err := wfMgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID:      "bugbash",
		WorkflowVersion: "1.1.1",
	})
	testutil.FailErr(t, "wfMgr.Starts.StartHuman failed", err)

	var marked bool
	spy.afterMark = func(ctx context.Context, runID, stage, output string) {
		if stage != "hunt_correctness" || runID != wfRun.ID {
			return
		}
		vars, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, runID)
		testutil.FailErr(t, "wfMgr.Store.Runs.GetScaffoldVars failed", err)
		stages, _ := vars["topology_stages"].(map[string]any)
		entry, _ := stages["hunt_correctness"].(map[string]any)
		if entry == nil || entry["complete"] != true {
			t.Fatalf("topology_stages = %v", vars["topology_stages"])
		}
		marked = true
	}

	spec := orchestration.TopologySpec{
		Pattern: orchestration.TopologyPipeline,
		Task:    "partial",
		Pipeline: &orchestration.PipelineSpec{
			Stages: []orchestration.PipelineStage{
				{Name: "hunt_correctness", AgentProfile: orchestration.ProfileCodeReviewer},
			},
		},
	}
	_, err = orch.Run(ctx, orchestration.RunRequest{
		SessionID: sess.ID,
		Topology:  spec,
		Input: map[string]any{
			"project_dir":      dir,
			"project_id":       testdbseed.DefaultProjectID,
			"workflow_run_id":  wfRun.ID,
			"workflow_id":      "bugbash",
			"workflow_version": "1.1.1",
		},
	})
	testutil.FailErr(t, "orch.Run failed", err)
	if !marked {
		t.Fatal("expected hunt_correctness stage marked in workflow scaffold vars")
	}
}

// A paused workflow starts no worker and keeps its topology run, which goes on
// once the workflow is resumed.
func TestPausedWorkflowHoldsItsTopologyRun(t *testing.T) {
	ctx := t.Context()
	rec := &recordingWorkers{order: make([]string, 0, 8)}
	refused := make(chan struct{})
	spy := &spyWorkflowRuns{refused: sync.OnceFunc(func() { close(refused) })}
	orch, wfMgr, _, _, sqlDB, dir := newWorkflowOrchestrator(t, rec, spy)
	sess := createOrchestrateSession(t, sqlDB, dir)

	wfRun, err := wfMgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID:      "bugbash",
		WorkflowVersion: "1.1.1",
	})
	testutil.FailErr(t, "wfMgr.Starts.StartHuman failed", err)

	spy.afterMark = func(ctx context.Context, runID, stage, output string) {
		if stage != "hunt_correctness" {
			return
		}
		if _, err := wfMgr.Controls.Pause(ctx, runID, "test_pause"); err != nil {
			t.Errorf("pause workflow: %v", err)
		}
	}

	spec := orchestration.TopologySpec{
		Pattern: orchestration.TopologyPipeline,
		Task:    "pause test",
		Pipeline: &orchestration.PipelineSpec{
			Stages: []orchestration.PipelineStage{
				{Name: "hunt_correctness", AgentProfile: orchestration.ProfileCodeReviewer},
				{Name: "hunt_edges", AgentProfile: orchestration.ProfilePathExplorer, InputFrom: []string{"hunt_correctness"}},
			},
		},
	}
	finished := make(chan error, 1)
	req := orchestration.RunRequest{
		SessionID: sess.ID,
		Topology:  spec,
		Input: map[string]any{
			"project_dir":      dir,
			"project_id":       testdbseed.DefaultProjectID,
			"workflow_run_id":  wfRun.ID,
			"workflow_id":      "bugbash",
			"workflow_version": "1.1.1",
		},
	}
	go func() {
		_, err := orch.Run(ctx, req)
		finished <- err
	}()
	select {
	case <-refused:
	case err := <-finished:
		t.Fatalf("the run ended while its workflow was paused: %v", err)
	}
	// A dispatch attempt may reach the admission gate while paused. Only
	// a committed job means that a worker was actually admitted.
	jobs := func() (count int) {
		testutil.FailErr(t, "count jobs", sqlDB.QueryRowContext(ctx, "SELECT count(*) FROM worker_jobs WHERE workflow_run_id = ?", wfRun.ID).Scan(&count))
		return count
	}
	if before := jobs(); before != 1 {
		t.Fatalf("%d workers ran while the workflow was paused, want the one before it", before)
	}
	paused, err := wfMgr.Store.Runs.Get(ctx, wfRun.ID)
	testutil.FailErr(t, "read paused workflow", err)
	if paused.Status != api.WorkflowRunStatusPaused {
		t.Fatalf("workflow is %s", paused.Status)
	}
	_, err = wfMgr.Controls.Resume(ctx, wfRun.ID)
	testutil.FailErr(t, "resume workflow", err)
	testutil.FailErr(t, "finish the topology", <-finished)
	if after := jobs(); after != 2 {
		t.Fatalf("%d workers ran, want both", after)
	}
}

func TestOrchestratorStatusReflectsPhase(t *testing.T) {
	ctx := context.Background()
	rec := &recordingWorkers{order: make([]string, 0, 8)}
	orch, wfMgr, _, _, sqlDB, dir := newWorkflowOrchestrator(t, rec, nil)
	sess := createOrchestrateSession(t, sqlDB, dir)

	result := runBugbashToExpand(t, ctx, orch, wfMgr, sess, dir)

	status, err := orch.Status(ctx, result.RunID)
	testutil.FailErr(t, "orch.Status failed", err)
	if status.Phase == "pipeline" || status.Phase == "done" {
		t.Fatalf("status phase = %q want workflow current phase", status.Phase)
	}
	if status.Phase != "expand" {
		t.Fatalf("status phase = %q want expand", status.Phase)
	}
}

func TestCanceledWorkflowRunEndsItsTopologyStatus(t *testing.T) {
	ctx := context.Background()
	rec := &recordingWorkers{order: make([]string, 0, 8)}
	orch, wfMgr, _, _, sqlDB, dir := newWorkflowOrchestrator(t, rec, nil)
	sess := createOrchestrateSession(t, sqlDB, dir)

	result := runBugbashToExpand(t, ctx, orch, wfMgr, sess, dir)

	active, err := wfMgr.Store.Runs.ActiveBySession(ctx, sess.ID)
	testutil.FailErr(t, "wfMgr.GetActive failed", err)
	if active == nil {
		t.Fatal("expected active workflow run")
	}

	before, err := orch.Status(ctx, result.RunID)
	testutil.FailErr(t, "read awaiting workflow status", err)
	if before.Active || before.Phase != active.CurrentPhase {
		t.Fatalf("awaiting workflow status = %+v, want inactive topology at %q", before, active.CurrentPhase)
	}

	_, err = wfMgr.Controls.Cancel(ctx, active.ID, "stopped by a person")
	testutil.FailErr(t, "cancel the workflow run", err)
	run, err := wfMgr.Store.Runs.Get(ctx, active.ID)
	testutil.FailErr(t, "wfMgr.Presentation.Get failed", err)
	if run.Status != api.WorkflowRunStatusCanceled {
		t.Fatalf("workflow status = %q", run.Status)
	}
	after, err := orch.Status(ctx, result.RunID)
	testutil.FailErr(t, "read canceled workflow status", err)
	if after.Active || after.Phase != string(api.WorkflowRunStatusCanceled) {
		t.Fatalf("canceled workflow still presents an executable phase: %+v", after)
	}
}

func TestBugbashWaveAdvanceFailurePreservesAllHuntStagesAndContinuesToTriage(t *testing.T) {
	ctx := t.Context()
	rec := &recordingWorkers{order: make([]string, 0, 8)}
	injected := errors.New("transient read failure after hunt wave")
	spy := &spyWorkflowRuns{failNextAdvance: injected}
	orch, wfMgr, _, _, sqlDB, dir := newWorkflowOrchestrator(t, rec, spy)
	sess := createOrchestrateSession(t, sqlDB, dir)

	wfRun, err := wfMgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	req := orchestration.RunRequest{
		SessionID: sess.ID, WorkflowID: "bugbash", WorkflowVersion: "1.1.1",
		Input: map[string]any{
			"project_dir": dir, "project_id": testdbseed.DefaultProjectID,
			"workflow_run_id": wfRun.ID, "workflow_id": "bugbash", "workflow_version": "1.1.1",
		},
	}
	if _, runErr := orch.Run(ctx, req); !errors.Is(runErr, injected) {
		t.Fatalf("first bugbash Run err = %v, want %v", runErr, injected)
	}
	if spy.recordCalls != 1 {
		t.Fatalf("RecordTopologyStages calls after 3-stage wave = %d, want 1", spy.recordCalls)
	}
	held, err := wfMgr.Store.Runs.Get(ctx, wfRun.ID)
	testutil.FailErr(t, "get held run", err)
	if held.Status != api.WorkflowRunStatusRunning || held.CurrentPhase != "hunt" {
		t.Fatalf("after failed wave advance = %s/%s, want running/hunt", held.Status, held.CurrentPhase)
	}
	vars, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, wfRun.ID)
	testutil.FailErr(t, "get scaffold vars after failed wave advance", err)
	for _, stage := range []string{"hunt_correctness", "hunt_edges", "hunt_races"} {
		if !runstate.TopologyStageComplete(vars, stage) {
			t.Fatalf("stage %s missing from topology_stages after failed wave advance: %v", stage, vars["topology_stages"])
		}
	}

	advanced, err := wfMgr.Phases.TryAutoAdvance(ctx, wfRun.ID)
	testutil.FailErr(t, "ordinary TryAutoAdvance to triage", err)
	if advanced.CurrentPhase != "triage" {
		t.Fatalf("phase after ordinary advance = %s, want triage", advanced.CurrentPhase)
	}

	_, err = orch.Run(ctx, req)
	testutil.FailErr(t, "resume bugbash pipeline at triage", err)
	finalRun, err := wfMgr.Store.Runs.Get(ctx, wfRun.ID)
	testutil.FailErr(t, "get final bugbash run", err)
	if finalRun.CurrentPhase != "expand" {
		t.Fatalf("final bugbash phase = %s, want expand", finalRun.CurrentPhase)
	}
	if len(rec.order) != 4 {
		t.Fatalf("total stages dispatched = %d (%v), want 4 (hunt must not re-run)", len(rec.order), rec.order)
	}
}

func TestFanOutAdvanceFailurePreservesStageAndAdvancesWithoutRerun(t *testing.T) {
	ctx := t.Context()
	rec := &recordingWorkers{order: make([]string, 0, 8)}
	injected := errors.New("transient read failure after fan_out")
	spy := &spyWorkflowRuns{failNextAdvance: injected}
	orch, wfMgr, _, _, sqlDB, dir := newWorkflowOrchestrator(t, rec, spy)
	sess := createOrchestrateSession(t, sqlDB, dir)

	wfRun, err := wfMgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "options", WorkflowVersion: "1.0.1", Request: "pick an architecture",
	})
	testutil.FailErr(t, "StartHuman options", err)

	req := orchestration.RunRequest{
		SessionID: sess.ID, WorkflowID: "options", WorkflowVersion: "1.0.1",
		Input: map[string]any{
			"project_dir": dir, "project_id": testdbseed.DefaultProjectID,
			"workflow_run_id": wfRun.ID, "workflow_id": "options", "workflow_version": "1.0.1",
		},
	}
	if _, runErr := orch.Run(ctx, req); !errors.Is(runErr, injected) {
		t.Fatalf("options fan_out Run err = %v, want %v", runErr, injected)
	}
	held, err := wfMgr.Store.Runs.Get(ctx, wfRun.ID)
	testutil.FailErr(t, "get held options run", err)
	if held.Status != api.WorkflowRunStatusRunning || held.CurrentPhase != "fan_out" {
		t.Fatalf("after failed fan_out advance = %s/%s, want running/fan_out", held.Status, held.CurrentPhase)
	}
	vars, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, wfRun.ID)
	testutil.FailErr(t, "get options scaffold vars", err)
	if !runstate.TopologyStageComplete(vars, orchestration.TopologyBindStageFanOut) {
		t.Fatalf("fan_out missing from topology_stages: %v", vars["topology_stages"])
	}

	advanced, err := wfMgr.Phases.TryAutoAdvance(ctx, wfRun.ID)
	testutil.FailErr(t, "ordinary TryAutoAdvance after fan_out", err)
	if advanced.CurrentPhase == "fan_out" {
		t.Fatalf("options run stayed in fan_out after ordinary advance")
	}
}
