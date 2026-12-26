package orchestration_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session/store"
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
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/workflowtest"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type tempDirWorkspaceBinder struct {
	t         *testing.T
	mu        sync.Mutex
	baseDir   string
	created   map[string]*workspace.Binding
	destroyed int
	onCreate  func(unitID string) error
}

func newTempDirWorkspaceBinder(t *testing.T) *tempDirWorkspaceBinder {
	t.Helper()
	return &tempDirWorkspaceBinder{
		t:       t,
		baseDir: t.TempDir(),
		created: map[string]*workspace.Binding{},
	}
}

func (b *tempDirWorkspaceBinder) CreateWorkerWorkspace(_ context.Context, _, unitID string) (*workspace.Binding, error) {
	b.mu.Lock()
	hook := b.onCreate
	b.mu.Unlock()
	if hook != nil {
		if err := hook(unitID); err != nil {
			return nil, err
		}
	}
	id := "ws-" + uuid.NewString()
	root := filepath.Join(b.baseDir, id)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	binding := &workspace.Binding{ID: id, Root: root}
	b.mu.Lock()
	b.created[unitID] = binding
	b.mu.Unlock()
	return binding, nil
}

func (b *tempDirWorkspaceBinder) DestroyWorkerWorkspace(_ context.Context, binding *workspace.Binding) error {
	b.mu.Lock()
	b.destroyed++
	b.mu.Unlock()
	if binding != nil && binding.Root != "" {
		return os.RemoveAll(binding.Root)
	}
	return nil
}

type isolatedDispatchWorkers struct {
	orchestration.TopologyWorkers
	onDispatch func(context.Context, string, string, *workspace.Binding) (*orchestration.TopologyUnit, error)
}

func (w *isolatedDispatchWorkers) DispatchUnit(ctx context.Context, batchID, unitID string, binding *workspace.Binding) (*orchestration.TopologyUnit, error) {
	if w.onDispatch != nil {
		return w.onDispatch(ctx, batchID, unitID, binding)
	}
	return w.TopologyWorkers.DispatchUnit(ctx, batchID, unitID, binding)
}

func TestIsolatedTopologyStoresCopyPathAndSurvivesStopBeforeDispatch(t *testing.T) {
	cases := []struct {
		name         string
		pattern      orchestration.TopologyPattern
		withWorkflow bool
	}{
		{"pack/no_workflow", orchestration.TopologyPack, false},
		{"pack/workflow", orchestration.TopologyPack, true},
		{"fan_out/no_workflow", orchestration.TopologyFanOut, false},
		{"fan_out/workflow", orchestration.TopologyFanOut, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newReworkFixture(t)
			var run *api.WorkflowRun
			if tc.withWorkflow {
				var err error
				run, err = f.wfMgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
					WorkflowID: "rework-flow", WorkflowVersion: "1.0.0",
				})
				testutil.FailErr(t, "start run", err)
			}

			spec := orchestration.TopologySpec{
				Pattern:       tc.pattern,
				WorkspaceMode: orchestration.WorkspaceIsolated,
				Task:          "isolated test",
			}
			if tc.pattern == orchestration.TopologyPack {
				spec.Pack = &orchestration.PackSpec{
					ProfileID: orchestration.ProfileImplementer,
					Count:     2,
				}
			} else {
				spec.FanOut = &orchestration.FanOutSpec{
					ProfileID: orchestration.ProfileImplementer,
					Subtasks:  []string{"part a", "part b"},
				}
			}

			binder := newTempDirWorkspaceBinder(t)
			var mu sync.Mutex
			storedRoots := map[string]string{}
			var dispatchMu sync.Mutex

			makeOrch := func(stopBeforeDispatch bool) (*orchestration.OrchestratorImpl, *workertopology.Runtime) {
				rt := workertopology.New(f.records, f.queue, f.tasks)
				agentReg := orchestration.NewMemoryAgentRegistry()
				testutil.FailErr(t, "load agent registry", orchestration.LoadRequiredAgentRegistry(ctx, agentReg))
				w := &isolatedDispatchWorkers{
					TopologyWorkers: rt,
					onDispatch: func(dCtx context.Context, batchID, unitID string, binding *workspace.Binding) (*orchestration.TopologyUnit, error) {
						if stopBeforeDispatch {
							return nil, context.Canceled
						}
						dispatchMu.Lock()
						defer dispatchMu.Unlock()
						settled, err := workertopologytest.DispatchAndSettleInWorkspace(dCtx, rt, f.queue, f.tasks, batchID, unitID, binding, api.WorkerResult{
							Status:  "complete",
							Summary: "done:" + unitID,
						})
						if err != nil {
							return nil, err
						}
						task, ok, err := f.tasks.ReadTask(dCtx, settled.JobID)
						if err != nil || !ok {
							t.Errorf("ReadTask(%s) ok=%v err=%v", settled.JobID, ok, err)
							return settled, nil
						}
						if task.WorkspacePath == f.dir || task.PrimaryRootPath() == f.dir {
							t.Errorf("isolated job %s fell back to project dir %s", task.ID, f.dir)
						}
						if binding == nil || task.WorkspacePath != binding.Root {
							t.Errorf("isolated job %s WorkspacePath = %q, want binding root %+v", task.ID, task.WorkspacePath, binding)
						}
						marker := filepath.Join(task.PrimaryRootPath(), unitID+".marker")
						if wErr := os.WriteFile(marker, []byte("written"), 0o600); wErr != nil {
							t.Errorf("write marker in isolated copy: %v", wErr)
						}
						if _, statErr := os.Stat(filepath.Join(f.dir, unitID+".marker")); !os.IsNotExist(statErr) {
							t.Errorf("isolated write polluted project dir %s", f.dir)
						}
						mu.Lock()
						storedRoots[unitID] = task.WorkspacePath
						mu.Unlock()
						return settled, nil
					},
				}
				var wfLifecycle *orchestration.WorkflowRunLifecycle
				if tc.withWorkflow {
					wfLifecycle = &orchestration.WorkflowRunLifecycle{
						Runs:     f.wfMgr.Store.Runs,
						Starts:   f.wfMgr.Starts,
						Controls: f.wfMgr.Controls,
						Policy:   f.wfMgr.Policy,
						Topology: f.wfMgr.Phases,
					}
				}
				return orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
					Workers:    w,
					Agents:     agentReg,
					Workspaces: binder,
					Workflows:  wfLifecycle,
				}), rt
			}

			input := map[string]any{
				"project_id":  f.sess.ProjectID,
				"project_dir": f.dir,
			}
			if tc.withWorkflow {
				input["workflow_run_id"] = run.ID
				input["workflow_id"] = run.WorkflowID
				input["workflow_version"] = run.WorkflowVersion
			}
			req := orchestration.RunRequest{
				SessionID: f.sess.ID,
				Topology:  spec,
				Input:     input,
			}

			// 1. Stop right after creating isolated copies and before starting jobs.
			orchStop, _ := makeOrch(true)
			if _, err := orchStop.Run(ctx, req); err == nil {
				t.Fatal("expected canceled error when stopping before dispatch")
			}

			// 2. Restart with a fresh runtime: each worker gets its own copy and job.
			orchRun, rt := makeOrch(false)
			_, err := orchRun.Run(ctx, req)
			testutil.FailErr(t, "restarted isolated run", err)
			if len(storedRoots) != 2 {
				t.Fatalf("stored isolated job roots = %v, want 2 distinct copies", storedRoots)
			}
			seen := map[string]bool{}
			for _, root := range storedRoots {
				if seen[root] {
					t.Fatalf("two isolated workers shared root %q", root)
				}
				seen[root] = true
			}

			// 3. Direct DispatchUnit without a binding on an isolated batch must fail.
			var batchID string
			if tc.withWorkflow {
				batchID, _, err = rt.BatchByWorkflowRun(ctx, run.ID)
			} else {
				batchID, _, err = rt.BatchBySession(ctx, f.sess.ID)
			}
			testutil.FailErr(t, "lookup batch", err)
			units, err := rt.ListUnits(ctx, batchID)
			testutil.FailErr(t, "list units", err)
			if _, err := rt.DispatchUnit(ctx, batchID, units[0].ID, nil); err == nil {
				t.Fatal("DispatchUnit without binding on isolated batch succeeded, want error")
			}
		})
	}
}

const singleStageWorkflowYAML = `
id: single-stage-flow
version: 1.0.0
name: Single Stage Flow
topology: single-stage-topo
phases:
  - id: work
    activity_label: Working
    bind_topology_stage: work
    complete_when: topology_stage_complete
    next: review
  - id: review
    activity_label: Reviewing
    complete_when: gates_satisfied
    gates: [plan_stub_valid]
    transitions:
      - id: rework
        label: Rework
        to: work
        actors: [human]
    next: done
  - id: done
    activity_label: Done
    terminal: true
controls:
  phase_advance: host
`

const singleStageTopologyYAML = `
id: single-stage-topo
pattern: pipeline
pipeline:
  stages:
    - name: work
      label: Work
      profile: path-explorer
`

func newSingleStageFixture(t *testing.T) *reworkFixture {
	t.Helper()
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "single-stage.db")
	dir := t.TempDir()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sessStore := store.NewSQL(sqlDB)
	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	manifest, err := workflowdef.ParseManifestYAML([]byte(singleStageWorkflowYAML))
	testutil.FailErr(t, "parse single-stage workflow", err)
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

	wfUnitID := extpacks.WorkflowUnitIDPrefix + "single-stage-flow"
	topoUnitID := extpacks.TopologyUnitID("single-stage-topo")
	cat := &extpacks.EffectiveCatalog{
		Loaded: map[string]extpacks.UnitEffective{
			wfUnitID: {
				ID: wfUnitID, Kind: extpacks.KindRootForUnitID(wfUnitID), WinnerPackID: "test",
				Content: []byte(singleStageWorkflowYAML), Status: extpacks.UnitStatusLoaded,
				Contributions: []extpacks.UnitContribution{{PackID: "test", Path: extpacks.OnDisk("workflows/single-stage-flow/workflow.yaml"), Content: []byte(singleStageWorkflowYAML)}},
			},
			topoUnitID: {
				ID: topoUnitID, Kind: extpacks.KindRootForUnitID(topoUnitID), WinnerPackID: "test",
				Content: []byte(singleStageTopologyYAML), Status: extpacks.UnitStatusLoaded,
				Contributions: []extpacks.UnitContribution{{PackID: "test", Path: extpacks.OnDisk("workflows/_topologies/single-stage-topo.yaml"), Content: []byte(singleStageTopologyYAML)}},
			},
		},
	}

	return &reworkFixture{
		sqlDB: sqlDB, records: records, queue: services.Queue, tasks: services.Tasks,
		wfMgr: wfMgr, sess: sess, dir: dir, catalog: cat,
	}
}

func TestPipelineRecordsStageFinishedBetweenReadingsAndIsIdempotent(t *testing.T) {
	t.Run("only_stage", func(t *testing.T) {
		ctx := t.Context()
		f := newSingleStageFixture(t)
		run, err := f.wfMgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "single-stage-flow", WorkflowVersion: "1.0.0",
		})
		testutil.FailErr(t, "start run", err)

		// Pre-create and settle the single stage before runPipeline reads records.
		rt := workertopology.New(f.records, f.queue, f.tasks)
		batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
			SessionID: f.sess.ID, ProjectID: f.sess.ProjectID, WorkspacePath: f.dir,
			Task: "pre-settled", Pattern: orchestration.TopologyPipeline, Status: orchestration.TopologyBatchActive,
			WorkflowID: run.WorkflowID, WorkflowVersion: run.WorkflowVersion, WorkflowRunID: run.ID,
		}, []orchestration.TopologyUnit{{
			ID: "u-work", WorkID: "work", AgentType: "path-explorer", Prompt: "work", Phase: "work", Status: api.LegStatusPending,
		}})
		testutil.FailErr(t, "create batch", err)
		_, err = workertopologytest.DispatchAndSettle(ctx, rt, f.queue, f.tasks, batch.ID, units[0].ID, api.WorkerResult{
			Status: "complete", Summary: "settled between readings",
		})
		testutil.FailErr(t, "settle stage before pipeline reading", err)

		orch, _ := f.newOrchestrator(t)
		_, err = orch.Run(ctx, orchestration.RunRequest{
			SessionID: f.sess.ID, WorkflowID: "single-stage-flow", WorkflowVersion: "1.0.0",
			Input: map[string]any{
				"project_id": f.sess.ProjectID, "project_dir": f.dir,
				"workflow_run_id": run.ID, "workflow_id": run.WorkflowID, "workflow_version": run.WorkflowVersion,
			},
		})
		testutil.FailErr(t, "run pipeline", err)
		got, err := f.wfMgr.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "get run", err)
		if got.CurrentPhase != "review" {
			t.Fatalf("phase = %q, want review", got.CurrentPhase)
		}
		// Recording the same stage a second time changes nothing (same revision and events).
		varsBefore, err := f.wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
		testutil.FailErr(t, "vars before duplicate record", err)
		var eventsBefore int
		testutil.FailErr(t, "count events before duplicate record", f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM workflow_event_outbox WHERE workflow_run_id = ?`, run.ID).Scan(&eventsBefore))
		testutil.FailErr(t, "duplicate RecordTopologyStages", f.wfMgr.Phases.RecordTopologyStages(ctx, run.ID, map[string]string{"work": "settled between readings"}, map[string][]string{"work": {units[0].ID}}, ""))
		afterDup, err := f.wfMgr.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "get run after duplicate record", err)
		var eventsAfter int
		testutil.FailErr(t, "count events after duplicate record", f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM workflow_event_outbox WHERE workflow_run_id = ?`, run.ID).Scan(&eventsAfter))
		if afterDup.Revision != got.Revision {
			t.Fatalf("duplicate RecordTopologyStages bumped revision %d -> %d", got.Revision, afterDup.Revision)
		}
		if eventsAfter != eventsBefore {
			t.Fatalf("duplicate RecordTopologyStages emitted events %d -> %d", eventsBefore, eventsAfter)
		}
		varsAfter, err := f.wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
		testutil.FailErr(t, "vars after duplicate record", err)
		if !runstate.TopologyStageComplete(varsBefore, "work") || !runstate.TopologyStageComplete(varsAfter, "work") {
			t.Fatalf("stage complete mark lost across duplicate record: before=%v after=%v", varsBefore, varsAfter)
		}
	})

	for _, settleStage := range []string{"prep", "build"} {
		t.Run("multi_stage_"+settleStage, func(t *testing.T) {
			ctx := t.Context()
			f := newReworkFixture(t)
			run, err := f.wfMgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
				WorkflowID: "rework-flow", WorkflowVersion: "1.0.0",
			})
			testutil.FailErr(t, "start run", err)

			// Settle prep first; for "build", also settle build in SQLite while
			// runPipeline is transitioning between readings.
			rt := workertopology.New(f.records, f.queue, f.tasks)
			batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
				SessionID: f.sess.ID, ProjectID: f.sess.ProjectID, WorkspacePath: f.dir,
				Task: "between-readings", Pattern: orchestration.TopologyPipeline, Status: orchestration.TopologyBatchActive,
				WorkflowID: run.WorkflowID, WorkflowVersion: run.WorkflowVersion, WorkflowRunID: run.ID,
			}, []orchestration.TopologyUnit{
				{ID: "u-prep", WorkID: "prep", AgentType: "path-explorer", Prompt: "prep", Phase: "prep", Status: api.LegStatusPending},
				{ID: "u-build", WorkID: "build", AgentType: "code-reviewer", Prompt: "build", Phase: "build", Status: api.LegStatusPending},
			})
			testutil.FailErr(t, "create batch", err)
			_, err = workertopologytest.DispatchAndSettle(ctx, rt, f.queue, f.tasks, batch.ID, units[0].ID, api.WorkerResult{
				Status: "complete", Summary: "prep settled",
			})
			testutil.FailErr(t, "settle prep", err)
			if settleStage == "build" {
				testutil.FailErr(t, "record prep", f.wfMgr.Phases.RecordTopologyStages(ctx, run.ID, map[string]string{"prep": "prep settled"}, map[string][]string{"prep": {units[0].ID}}, ""))
				_, advErr := f.wfMgr.Phases.TryAutoAdvance(ctx, run.ID)
				testutil.FailErr(t, "advance to build", advErr)
				_, err = workertopologytest.DispatchAndSettle(ctx, rt, f.queue, f.tasks, batch.ID, units[1].ID, api.WorkerResult{
					Status: "complete", Summary: "build settled",
				})
				testutil.FailErr(t, "settle build", err)
			}

			orch, _ := f.newOrchestrator(t)
			_, err = orch.Run(ctx, orchestration.RunRequest{
				SessionID: f.sess.ID, WorkflowID: "rework-flow", WorkflowVersion: "1.0.0",
				Input: map[string]any{
					"project_id": f.sess.ProjectID, "project_dir": f.dir,
					"workflow_run_id": run.ID, "workflow_id": run.WorkflowID, "workflow_version": run.WorkflowVersion,
				},
			})
			testutil.FailErr(t, "run pipeline", err)
			got, err := f.wfMgr.Store.Runs.Get(ctx, run.ID)
			testutil.FailErr(t, "get run", err)
			if got.CurrentPhase != "review" {
				t.Fatalf("phase = %q, want review", got.CurrentPhase)
			}
		})
	}
}

func TestPipelineReentersPhaseDuringLastWave(t *testing.T) {
	for _, multi := range []bool{false, true} {
		name := "single_stage"
		if multi {
			name = "multi_stage"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			var f *reworkFixture
			wfID := "single-stage-flow"
			targetStage := "work"
			if multi {
				f = newReworkFixture(t)
				wfID = "rework-flow"
				targetStage = "build"
			} else {
				f = newSingleStageFixture(t)
			}
			run, err := f.wfMgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
				WorkflowID: wfID, WorkflowVersion: "1.0.0",
			})
			testutil.FailErr(t, "start run", err)

			rt := workertopology.New(f.records, f.queue, f.tasks)
			var mu sync.Mutex
			dispatches := map[string]int{}
			reworkedOnce := false
			w := &reworkWorkers{
				TopologyWorkers: rt,
				onDispatch: func(dCtx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
					u, uErr := rt.GetUnit(dCtx, batchID, unitID)
					if uErr != nil {
						return nil, uErr
					}
					mu.Lock()
					dispatches[u.WorkID]++
					shouldRework := !reworkedOnce && u.WorkID == targetStage
					if shouldRework {
						reworkedOnce = true
					}
					mu.Unlock()
					settled, sErr := workertopologytest.DispatchAndSettle(dCtx, rt, f.queue, f.tasks, batchID, unitID, api.WorkerResult{
						Status: "complete", Summary: "done:" + u.WorkID,
					})
					if sErr != nil {
						return nil, sErr
					}
					if shouldRework {
						// Record and advance to review, then immediately fire rework
						// while the last wave is still returning so the old worker is
						// superseded before runPipeline checks completion.
						testutil.FailErr(t, "record before rework", f.wfMgr.Phases.RecordTopologyStages(dCtx, run.ID, map[string]string{targetStage: "first"}, map[string][]string{targetStage: {unitID}}, ""))
						_, advErr := f.wfMgr.Phases.TryAutoAdvance(dCtx, run.ID)
						testutil.FailErr(t, "advance to review", advErr)
						_, rwErr := f.wfMgr.Phases.FireTransition(dCtx, run.ID, "rework", "human")
						testutil.FailErr(t, "fire rework during last wave", rwErr)
					}
					return settled, nil
				},
			}
			agentReg := orchestration.NewMemoryAgentRegistry()
			testutil.FailErr(t, "load agent registry", orchestration.LoadRequiredAgentRegistry(ctx, agentReg))
			orch := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
				Workers: w,
				Agents:  agentReg,
				Catalog: func() (*extpacks.EffectiveCatalog, error) { return f.catalog, nil },
				Workflows: &orchestration.WorkflowRunLifecycle{
					Runs: f.wfMgr.Store.Runs, Starts: f.wfMgr.Starts,
					Controls: f.wfMgr.Controls, Policy: f.wfMgr.Policy, Topology: f.wfMgr.Phases,
				},
			})

			req := orchestration.RunRequest{
				SessionID: f.sess.ID, WorkflowID: wfID, WorkflowVersion: "1.0.0",
				Input: map[string]any{
					"project_id": f.sess.ProjectID, "project_dir": f.dir,
					"workflow_run_id": run.ID, "workflow_id": run.WorkflowID, "workflow_version": run.WorkflowVersion,
				},
			}
			_, err = orch.Run(ctx, req)
			if !errors.Is(err, orchestration.ErrTopologyUnitNotFound) {
				t.Fatalf("first run err = %v, want ErrTopologyUnitNotFound", err)
			}
			mid, err := f.wfMgr.Store.Runs.Get(ctx, run.ID)
			testutil.FailErr(t, "get run after superseded exit", err)
			if mid.Status != api.WorkflowRunStatusRunning {
				t.Fatalf("run status after superseded exit = %q, want running", mid.Status)
			}
			_, err = orch.Run(ctx, req)
			testutil.FailErr(t, "run new visit after superseded exit", err)

			got, err := f.wfMgr.Store.Runs.Get(ctx, run.ID)
			testutil.FailErr(t, "get final run", err)
			if got.CurrentPhase != "review" {
				t.Fatalf("final phase = %q, want review", got.CurrentPhase)
			}
			if dispatches[targetStage] != 2 {
				t.Fatalf("stage %q dispatched %d times, want 2 (initial + reworked)", targetStage, dispatches[targetStage])
			}
		})
	}
}
