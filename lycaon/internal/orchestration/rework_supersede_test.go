package orchestration_test

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/testutil/workertopologytest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workertopology"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/workflowtest"
	"github.com/lycaon/lycaon/pkg/api"
)

const reworkWorkflowYAML = `
id: rework-flow
version: 1.0.0
name: Rework Flow
topology: rework-topo
phases:
  - id: prep
    activity_label: Preparing
    bind_topology_stage: prep
    complete_when: topology_stage_complete
    next: build
  - id: build
    activity_label: Building
    bind_topology_stage: build
    complete_when: topology_stage_complete
    next: review
  - id: review
    activity_label: Reviewing
    complete_when: gates_satisfied
    gates: [plan_stub_valid]
    transitions:
      - id: rework
        label: Rework
        to: build
        actors: [human]
    next: done
  - id: done
    activity_label: Done
    terminal: true
controls:
  phase_advance: host
`

const reworkTopologyYAML = `
id: rework-topo
pattern: pipeline
pipeline:
  stages:
    - name: prep
      label: Prep
      profile: path-explorer
    - name: build
      label: Build
      profile: code-reviewer
      input_from: [prep]
`

type reworkFixture struct {
	sqlDB   db.Handle
	records *workerrecords.Store
	queue   worker.WorkerQueue
	tasks   worker.WorkerTasks
	wfMgr   *workflow.RunManager
	sess    *api.Session
	dir     string
	catalog *extpacks.EffectiveCatalog
	mu      sync.Mutex
	order   []string
}

func newReworkFixture(t *testing.T) *reworkFixture {
	t.Helper()
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "rework.db")
	dir := t.TempDir()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sessStore := store.NewSQL(sqlDB)
	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	manifest, err := workflowdef.ParseManifestYAML([]byte(reworkWorkflowYAML))
	testutil.FailErr(t, "parse rework workflow", err)
	manifest = workflowdef.FinalizeManifest(manifest)
	reg := workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		workflowdef.ManifestKey(manifest.ID, manifest.Version): manifest,
	})
	wfStore := workflowpersistence.New(sqlDB)
	wfMgr := workflow.NewManager(wfStore, sessStore, reg, nil)
	workflowtest.WireBlueprintDeps(wfMgr, dir)
	condReg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions registry", err)
	wfMgr.SetConditionRegistry(condReg)

	records := workerrecords.New(sqlDB)
	services := worker.NewSQLServices(sqlDB, 10)
	services.Queue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: wfMgr.Policy, Tasks: wfMgr.Fanout})

	wfUnitID := extpacks.WorkflowUnitIDPrefix + "rework-flow"
	topoUnitID := extpacks.TopologyUnitID("rework-topo")
	cat := &extpacks.EffectiveCatalog{
		Loaded: map[string]extpacks.UnitEffective{
			wfUnitID: {
				ID: wfUnitID, Kind: extpacks.KindRootForUnitID(wfUnitID), WinnerPackID: "test",
				Content: []byte(reworkWorkflowYAML), Status: extpacks.UnitStatusLoaded,
				Contributions: []extpacks.UnitContribution{{PackID: "test", Path: extpacks.OnDisk("workflows/rework-flow/workflow.yaml"), Content: []byte(reworkWorkflowYAML)}},
			},
			topoUnitID: {
				ID: topoUnitID, Kind: extpacks.KindRootForUnitID(topoUnitID), WinnerPackID: "test",
				Content: []byte(reworkTopologyYAML), Status: extpacks.UnitStatusLoaded,
				Contributions: []extpacks.UnitContribution{{PackID: "test", Path: extpacks.OnDisk("workflows/_topologies/rework-topo.yaml"), Content: []byte(reworkTopologyYAML)}},
			},
		},
	}

	return &reworkFixture{
		sqlDB:   sqlDB,
		records: records,
		queue:   services.Queue,
		tasks:   services.Tasks,
		wfMgr:   wfMgr,
		sess:    sess,
		dir:     dir,
		catalog: cat,
	}
}

type reworkWorkers struct {
	orchestration.TopologyWorkers
	onDispatch func(context.Context, string, string) (*orchestration.TopologyUnit, error)
}

func (r *reworkWorkers) DispatchUnit(ctx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
	return r.onDispatch(ctx, batchID, unitID)
}

func (f *reworkFixture) newOrchestrator(t *testing.T) (*orchestration.OrchestratorImpl, *workertopology.Runtime) {
	t.Helper()
	ctx := t.Context()
	topoRuntime := workertopology.New(f.records, f.queue, f.tasks)
	topoRuntime.Coordination = admissiontest.Allow()
	rec := &reworkWorkers{
		TopologyWorkers: topoRuntime,
		onDispatch: func(dCtx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
			unit, err := topoRuntime.GetUnit(dCtx, batchID, unitID)
			if err != nil {
				return nil, err
			}
			f.mu.Lock()
			f.order = append(f.order, unit.WorkID)
			f.mu.Unlock()
			return workertopologytest.DispatchAndSettle(dCtx, topoRuntime, f.queue, f.tasks, batchID, unitID, api.WorkerResult{
				Status:           "complete",
				Summary:          "output:" + unit.WorkID,
				CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete},
			})
		},
	}
	agentReg := orchestration.NewMemoryAgentRegistry()
	testutil.FailErr(t, "load agent registry", orchestration.LoadRequiredAgentRegistry(ctx, agentReg))
	orch := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
		Workers: rec,
		Agents:  agentReg,
		Workflows: &orchestration.WorkflowRunLifecycle{
			Runs:     f.wfMgr.Store.Runs,
			Starts:   f.wfMgr.Starts,
			Controls: f.wfMgr.Controls,
			Policy:   f.wfMgr.Policy,
			Topology: f.wfMgr.Phases,
		},
		Catalog: func() (*extpacks.EffectiveCatalog, error) { return f.catalog, nil },
	})
	return orch, topoRuntime
}

func (f *reworkFixture) runRequest(run *api.WorkflowRun) orchestration.RunRequest {
	return orchestration.RunRequest{
		SessionID:       f.sess.ID,
		WorkflowID:      run.WorkflowID,
		WorkflowVersion: run.WorkflowVersion,
		Input: map[string]any{
			"project_id":       f.sess.ProjectID,
			"project_dir":      f.dir,
			"workflow_run_id":  run.ID,
			"workflow_id":      run.WorkflowID,
			"workflow_version": run.WorkflowVersion,
		},
	}
}

func (f *reworkFixture) dispatched() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.order)
}

func TestReworkSupersedesPhaseWorkersAcrossRestartAndInProcess(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "no_restart"
		if restart {
			name = "after_restart"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newReworkFixture(t)
			orch, _ := f.newOrchestrator(t)

			run, err := f.wfMgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
				WorkflowID: "rework-flow", WorkflowVersion: "1.0.0",
			})
			testutil.FailErr(t, "start rework-flow", err)

			// First visit runs prep then build and advances to review.
			res1, err := orch.Run(ctx, f.runRequest(run))
			testutil.FailErr(t, "first visit run", err)
			if res1.StageOutputs["prep"] != "output:prep" || res1.StageOutputs["build"] != "output:build" {
				t.Fatalf("first visit outputs = %+v", res1.StageOutputs)
			}
			got, err := f.wfMgr.Store.Runs.Get(ctx, run.ID)
			testutil.FailErr(t, "get run in review", err)
			if got.CurrentPhase != "review" {
				t.Fatalf("phase after first visit = %q, want review", got.CurrentPhase)
			}
			if d := f.dispatched(); !slices.Equal(d, []string{"prep", "build"}) {
				t.Fatalf("first visit dispatches = %v, want [prep build]", d)
			}

			// Choose rework back to build: supersedes build's worker but keeps prep's worker.
			reentered, err := f.wfMgr.Phases.FireTransition(ctx, run.ID, "rework", workflowdef.TransitionActorHuman)
			testutil.FailErr(t, "fire rework transition", err)
			if reentered.CurrentPhase != "build" {
				t.Fatalf("phase after rework = %q, want build", reentered.CurrentPhase)
			}

			workers, err := f.records.ByWorkflowRun(ctx, run.ID)
			testutil.FailErr(t, "list workers after rework", err)
			for _, w := range workers {
				if w.WorkflowPhase == "build" && w.ClosedReason != workerrecords.CloseSuperseded {
					t.Fatalf("build worker %s closed_reason = %q, want superseded", w.ID, w.ClosedReason)
				}
				if w.WorkflowPhase == "prep" && w.ClosedReason != "" {
					t.Fatalf("prep worker %s closed_reason = %q, want open", w.ID, w.ClosedReason)
				}
			}

			runner := orch
			if restart {
				runner, _ = f.newOrchestrator(t)
			}
			res2, err := runner.Run(ctx, f.runRequest(reentered))
			testutil.FailErr(t, "second visit run", err)
			if res2.StageOutputs["prep"] != "output:prep" || res2.StageOutputs["build"] != "output:build" {
				t.Fatalf("second visit outputs = %+v", res2.StageOutputs)
			}
			if d := f.dispatched(); !slices.Equal(d, []string{"prep", "build", "build"}) {
				t.Fatalf("dispatches after rework (%s) = %v, want [prep build build]", name, d)
			}
		})
	}
}

func TestRestartInFirstVisitReusesCompletedStage(t *testing.T) {
	ctx := t.Context()
	f := newReworkFixture(t)
	orch1, _ := f.newOrchestrator(t)

	run, err := f.wfMgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "rework-flow", WorkflowVersion: "1.0.0",
	})
	testutil.FailErr(t, "start rework-flow", err)

	// Simulate shutdown once the pause is durable. A pause alone waits for resume.
	first, shutdown := context.WithCancel(ctx)
	defer shutdown()
	f.wfMgr.Phases.PhaseEnterHook = func(enterCtx context.Context, rc *workflowphases.RunContext, phase workflowdef.PhaseDef) error {
		if rc != nil && phase.ID == "build" {
			_, err := f.wfMgr.Controls.Pause(enterCtx, rc.RunID, "pause before build")
			shutdown()
			return err
		}
		return nil
	}
	_, _ = orch1.Run(first, f.runRequest(run))
	if d := f.dispatched(); !slices.Equal(d, []string{"prep"}) {
		t.Fatalf("before restart dispatches = %v, want [prep]", d)
	}
	f.wfMgr.Phases.PhaseEnterHook = nil
	resumed, err := f.wfMgr.Controls.Resume(ctx, run.ID)
	testutil.FailErr(t, "resume run", err)

	// Restart with a fresh orchestrator and workertopology.Runtime: prep is reused, only build runs.
	orch2, _ := f.newOrchestrator(t)
	_, err = orch2.Run(ctx, f.runRequest(resumed))
	testutil.FailErr(t, "run after restart in first visit", err)
	if d := f.dispatched(); !slices.Equal(d, []string{"prep", "build"}) {
		t.Fatalf("dispatches across first-visit restart = %v, want [prep build]", d)
	}
}

func TestLateResultOfSupersededWorkerMarksNothing(t *testing.T) {
	ctx := t.Context()
	f := newReworkFixture(t)
	orch, _ := f.newOrchestrator(t)

	run, err := f.wfMgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "rework-flow", WorkflowVersion: "1.0.0",
	})
	testutil.FailErr(t, "start rework-flow", err)
	_, err = orch.Run(ctx, f.runRequest(run))
	testutil.FailErr(t, "first visit run", err)

	workers, err := f.records.ByWorkflowRun(ctx, run.ID)
	testutil.FailErr(t, "list workers", err)
	var firstBuildWorkerID string
	for _, w := range workers {
		if w.WorkflowPhase == "build" {
			firstBuildWorkerID = w.ID
		}
	}
	if firstBuildWorkerID == "" {
		t.Fatal("expected build worker id from first visit")
	}

	_, err = f.wfMgr.Phases.FireTransition(ctx, run.ID, "rework", workflowdef.TransitionActorHuman)
	testutil.FailErr(t, "fire rework", err)

	// Late result arriving from the superseded visit-1 worker must mark nothing.
	testutil.FailErr(t, "late RecordTopologyStages", f.wfMgr.Phases.RecordTopologyStages(
		ctx, run.ID,
		map[string]string{"build": "stale-visit-1"},
		map[string][]string{"build": {firstBuildWorkerID}},
		"",
	))
	vars, err := f.wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "get scaffold vars", err)
	if runstate.TopologyStageComplete(vars, "build") {
		t.Fatal("late result of superseded worker marked build complete")
	}
	advanced, err := f.wfMgr.Phases.TryAutoAdvance(ctx, run.ID)
	testutil.FailErr(t, "TryAutoAdvance after late result", err)
	if advanced.CurrentPhase != "build" {
		t.Fatalf("phase after late superseded result = %q, want build", advanced.CurrentPhase)
	}
}

func TestFailedReworkTransactionRollsBackStepAndSuperseding(t *testing.T) {
	ctx := t.Context()
	f := newReworkFixture(t)
	orch, _ := f.newOrchestrator(t)

	run, err := f.wfMgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "rework-flow", WorkflowVersion: "1.0.0",
	})
	testutil.FailErr(t, "start rework-flow", err)
	_, err = orch.Run(ctx, f.runRequest(run))
	testutil.FailErr(t, "first visit run", err)

	_, err = f.sqlDB.ExecContext(ctx, `CREATE TRIGGER fail_rework_cmd BEFORE INSERT ON workflow_commands BEGIN SELECT RAISE(ABORT, 'injected tx failure'); END`)
	testutil.FailErr(t, "install abort trigger", err)
	defer func() {
		_, _ = f.sqlDB.ExecContext(ctx, `DROP TRIGGER IF EXISTS fail_rework_cmd`)
	}()

	if _, err := f.wfMgr.Phases.FireTransition(ctx, run.ID, "rework", workflowdef.TransitionActorHuman); err == nil {
		t.Fatal("expected FireTransition to fail when workflow_commands insert aborts")
	}
	got, err := f.wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get run after failed tx", err)
	if got.CurrentPhase != "review" {
		t.Fatalf("phase after rolled-back rework = %q, want review", got.CurrentPhase)
	}
	workers, err := f.records.ByWorkflowRun(ctx, run.ID)
	testutil.FailErr(t, "list workers after failed tx", err)
	for _, w := range workers {
		if w.WorkflowPhase == "build" && w.ClosedReason != "" {
			t.Fatalf("build worker %s was closed (%q) despite rolled-back transaction", w.ID, w.ClosedReason)
		}
	}
}
