package orchestration_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/conditions"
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
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/workflowtest"
	"github.com/lycaon/lycaon/pkg/api"
)

type pauseBeforeFailControls struct {
	orchestration.WorkflowControls
	pause func(context.Context, string) error
	armed bool
}

func (c *pauseBeforeFailControls) Fail(ctx context.Context, runID string, failure api.WorkflowFailure) (*api.WorkflowRun, error) {
	if c.armed {
		c.armed = false
		if err := c.pause(ctx, runID); err != nil {
			return nil, err
		}
	}
	return c.WorkflowControls.Fail(ctx, runID, failure)
}

func TestPauseBetweenStepFailureAndWritePreservesPauseForAllPatterns(t *testing.T) {
	patterns := []struct {
		name string
		spec orchestration.TopologySpec
	}{
		{
			name: "pipeline",
			spec: orchestration.TopologySpec{
				Pattern: orchestration.TopologyPipeline,
				Task:    "test pipeline",
				Pipeline: &orchestration.PipelineSpec{
					Stages: []orchestration.PipelineStage{{Name: "prep", AgentProfile: "path-explorer"}},
				},
			},
		},
		{
			name: "supervisor",
			spec: orchestration.TopologySpec{
				Pattern: orchestration.TopologySupervisor,
				Task:    "test supervisor",
				Supervisor: &orchestration.SupervisorSpec{
					ProfileIDs: []string{"path-explorer", "code-reviewer"},
				},
			},
		},
		{
			name: "fan_out",
			spec: orchestration.TopologySpec{
				Pattern: orchestration.TopologyFanOut,
				Task:    "test fanout",
				FanOut: &orchestration.FanOutSpec{
					ProfileID: "path-explorer",
					Subtasks:  []string{"inspect"},
				},
			},
		},
		{
			name: "pack",
			spec: orchestration.TopologySpec{
				Pattern: orchestration.TopologyPack,
				Task:    "test pack",
				Pack: &orchestration.PackSpec{
					ProfileID: "path-explorer",
					Count:     1,
				},
			},
		},
	}

	for _, tc := range patterns {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newReworkFixture(t)
			run, err := f.wfMgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
				WorkflowID: "rework-flow", WorkflowVersion: "1.0.0",
			})
			testutil.FailErr(t, "start run", err)

			controls := &pauseBeforeFailControls{
				WorkflowControls: f.wfMgr.Controls,
				armed:            true,
				pause: func(pCtx context.Context, runID string) error {
					_, pErr := f.wfMgr.Controls.Pause(pCtx, runID, "user paused during step failure")
					return pErr
				},
			}
			_, topoRuntime := f.newOrchestrator(t)
			failDispatch := &reworkWorkers{
				TopologyWorkers: topoRuntime,
				onDispatch: func(context.Context, string, string) (*orchestration.TopologyUnit, error) {
					return nil, errors.New("synthetic step failure")
				},
			}
			agentReg := orchestration.NewMemoryAgentRegistry()
			testutil.FailErr(t, "load agent registry", orchestration.LoadRequiredAgentRegistry(ctx, agentReg))
			orch := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
				Workers: failDispatch,
				Agents:  agentReg,
				Workflows: &orchestration.WorkflowRunLifecycle{
					Runs:     f.wfMgr.Store.Runs,
					Starts:   f.wfMgr.Starts,
					Controls: controls,
					Policy:   f.wfMgr.Policy,
					Topology: f.wfMgr.Phases,
				},
			})

			req := orchestration.RunRequest{
				SessionID: f.sess.ID,
				Topology:  tc.spec,
				Input: map[string]any{
					"project_id":       f.sess.ProjectID,
					"project_dir":      f.dir,
					"workflow_run_id":  run.ID,
					"workflow_id":      run.WorkflowID,
					"workflow_version": run.WorkflowVersion,
				},
			}
			_, runErr := orch.Run(ctx, req)
			if _, ok := runstate.IsNotRunnable(runErr); !ok {
				t.Fatalf("pattern %s Run err = %v, want NotRunnableError", tc.name, runErr)
			}
			got, err := f.wfMgr.Store.Runs.Get(ctx, run.ID)
			testutil.FailErr(t, "get paused run", err)
			if got.Status != api.WorkflowRunStatusPaused || got.Failure != nil {
				t.Fatalf("pattern %s overwrote pause: status=%q failure=%+v", tc.name, got.Status, got.Failure)
			}

			// Resume restores running state and subsequent failure settles cleanly.
			resumed, err := f.wfMgr.Controls.Resume(ctx, run.ID)
			testutil.FailErr(t, "resume paused run", err)
			if resumed.Status != api.WorkflowRunStatusRunning {
				t.Fatalf("resumed status = %q, want running", resumed.Status)
			}
		})
	}
}

type supervisorPauseWorkers struct {
	orchestration.TopologyWorkers
	onCreate   func(context.Context, orchestration.TopologyBatch, []orchestration.TopologyUnit) error
	onDispatch func(context.Context, string, string) (*orchestration.TopologyUnit, error)
}

func (w *supervisorPauseWorkers) CreateBatch(ctx context.Context, batch orchestration.TopologyBatch, units []orchestration.TopologyUnit) (*orchestration.TopologyBatch, []orchestration.TopologyUnit, error) {
	created, createdUnits, err := w.TopologyWorkers.CreateBatch(ctx, batch, units)
	if err != nil {
		return nil, nil, err
	}
	if w.onCreate != nil {
		if hookErr := w.onCreate(ctx, *created, createdUnits); hookErr != nil {
			return nil, nil, hookErr
		}
	}
	return created, createdUnits, nil
}

func (w *supervisorPauseWorkers) DispatchUnit(ctx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
	if w.onDispatch != nil {
		return w.onDispatch(ctx, batchID, unitID)
	}
	return w.TopologyWorkers.DispatchUnit(ctx, batchID, unitID)
}

func TestSupervisorPauseResumeAndRestartReusesWorkers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	f := newReworkFixture(t)
	run, err := f.wfMgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "rework-flow", WorkflowVersion: "1.0.0",
	})
	testutil.FailErr(t, "start run", err)

	spec := orchestration.TopologySpec{
		Pattern: orchestration.TopologySupervisor,
		Task:    "coordinate review",
		Supervisor: &orchestration.SupervisorSpec{
			Strategy:   orchestration.TeamStrategySequential,
			ProfileIDs: []string{"path-explorer", "code-reviewer"},
		},
	}
	req := orchestration.RunRequest{
		SessionID: f.sess.ID,
		Topology:  spec,
		Input: map[string]any{
			"project_id":       f.sess.ProjectID,
			"project_dir":      f.dir,
			"workflow_run_id":  run.ID,
			"workflow_id":      run.WorkflowID,
			"workflow_version": run.WorkflowVersion,
		},
	}

	dispatchCounts := map[string]int{}
	var initialIDs []string
	pauseOnCreate := true
	pauseAfterFirst := true

	makeOrch := func(stop context.CancelFunc) *orchestration.OrchestratorImpl {
		_, topoRuntime := f.newOrchestrator(t)
		agentReg := orchestration.NewMemoryAgentRegistry()
		testutil.FailErr(t, "load agent registry", orchestration.LoadRequiredAgentRegistry(ctx, agentReg))
		w := &supervisorPauseWorkers{
			TopologyWorkers: topoRuntime,
			onCreate: func(cCtx context.Context, _ orchestration.TopologyBatch, units []orchestration.TopologyUnit) error {
				for _, u := range units {
					if u.Phase == "" {
						t.Errorf("supervisor unit %q missing bound phase", u.WorkID)
					}
					initialIDs = append(initialIDs, u.ID)
				}
				if pauseOnCreate {
					pauseOnCreate = false
					_, pErr := f.wfMgr.Controls.Pause(cCtx, run.ID, "paused before worker start")
					if pErr == nil {
						stop()
					}
					return pErr
				}
				return nil
			},
			onDispatch: func(dCtx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
				dispatchCounts[unitID]++
				u, uErr := topoRuntime.GetUnit(dCtx, batchID, unitID)
				if uErr != nil {
					return nil, uErr
				}
				settled, sErr := workertopologytest.DispatchAndSettle(dCtx, topoRuntime, f.queue, f.tasks, batchID, unitID, api.WorkerResult{
					Status:           "complete",
					Summary:          u.WorkID + " summary",
					CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete},
				})
				if sErr != nil {
					return nil, sErr
				}
				if pauseAfterFirst && u.WorkID == "Supervisor" {
					pauseAfterFirst = false
					if _, pErr := f.wfMgr.Controls.Pause(dCtx, run.ID, "paused after supervisor finished"); pErr != nil {
						return nil, pErr
					}
					stop()
				}
				return settled, nil
			},
		}
		return orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
			Workers: w,
			Agents:  agentReg,
			Workflows: &orchestration.WorkflowRunLifecycle{
				Runs:     f.wfMgr.Store.Runs,
				Starts:   f.wfMgr.Starts,
				Controls: f.wfMgr.Controls,
				Policy:   f.wfMgr.Policy,
				Topology: f.wfMgr.Phases,
			},
		})
	}

	// A pause keeps the orchestration alive. Stop its context after the
	// pause is durable to simulate losing the process at that point.
	before1, stop1 := context.WithCancel(ctx)
	defer stop1()
	_, err = makeOrch(stop1).Run(before1, req)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("first run err = %v, want cancellation", err)
	}
	if len(initialIDs) != 2 {
		t.Fatalf("initial supervisor units = %d, want 2", len(initialIDs))
	}
	if len(dispatchCounts) != 0 {
		t.Fatalf("expected 0 dispatches before resume, got %v", dispatchCounts)
	}

	// 2. Resume after simulated restart (fresh orchestrator & topology runtime):
	//    reuses same batch/workers, dispatches Supervisor once, then pauses before worker 2.
	_, err = f.wfMgr.Controls.Resume(ctx, run.ID)
	testutil.FailErr(t, "resume after create pause", err)
	before2, stop2 := context.WithCancel(ctx)
	defer stop2()
	_, err = makeOrch(stop2).Run(before2, req)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("second run err = %v, want cancellation", err)
	}
	if dispatchCounts[initialIDs[0]] != 1 || dispatchCounts[initialIDs[1]] != 0 {
		t.Fatalf("after first worker pause dispatches = %v, want [1, 0]", dispatchCounts)
	}

	// 3. Resume after second simulated restart:
	//    Supervisor is NOT re-dispatched, worker 2 runs once, both results count.
	_, err = f.wfMgr.Controls.Resume(ctx, run.ID)
	testutil.FailErr(t, "resume after first worker pause", err)
	orch3 := makeOrch(cancel)
	res, err := orch3.Run(ctx, req)
	testutil.FailErr(t, "final supervisor run", err)
	if dispatchCounts[initialIDs[0]] != 1 || dispatchCounts[initialIDs[1]] != 1 {
		t.Fatalf("final dispatch counts = %v, want each worker started once", dispatchCounts)
	}
	if res.StageOutputs["path-explorer"] != "Supervisor summary" || res.StageOutputs["code-reviewer"] != "code-reviewer summary" {
		t.Fatalf("unexpected supervisor outputs: %+v", res.StageOutputs)
	}
}

type partialBatchCase struct {
	name      string
	spec      orchestration.TopologySpec
	seedUnits []orchestration.TopologyUnit
}

func partialBatchCases() []partialBatchCase {
	return []partialBatchCase{
		{
			name: "pipeline",
			spec: orchestration.TopologySpec{
				Pattern: orchestration.TopologyPipeline,
				Task:    "partial pipeline",
				Pipeline: &orchestration.PipelineSpec{
					Stages: []orchestration.PipelineStage{
						{Name: "prep", AgentProfile: "path-explorer"},
						{Name: "build", AgentProfile: "code-reviewer", InputFrom: []string{"prep"}},
					},
				},
			},
			seedUnits: []orchestration.TopologyUnit{
				{ID: "u-prep", WorkID: "prep", AgentType: "path-explorer", Prompt: "prep", Phase: "prep", Status: api.LegStatusPending},
				{ID: "u-build", WorkID: "build", AgentType: "code-reviewer", Prompt: "build", Phase: "build", Status: api.LegStatusPending},
			},
		},
		{
			name: "supervisor",
			spec: orchestration.TopologySpec{
				Pattern: orchestration.TopologySupervisor,
				Task:    "partial supervisor",
				Supervisor: &orchestration.SupervisorSpec{
					Strategy:   orchestration.TeamStrategySequential,
					ProfileIDs: []string{"path-explorer", "code-reviewer", orchestration.ProfileRepoResearcher},
				},
			},
			seedUnits: []orchestration.TopologyUnit{
				{ID: "u-sup", WorkID: "Supervisor", AgentType: "path-explorer", Prompt: "partial supervisor", Phase: "prep", Status: api.LegStatusPending},
				{ID: "u-w1", WorkID: "code-reviewer", AgentType: "code-reviewer", ParentID: "u-sup", Prompt: "partial supervisor", Phase: "prep", Status: api.LegStatusPending},
				{ID: "u-w2", WorkID: orchestration.ProfileRepoResearcher, AgentType: orchestration.ProfileRepoResearcher, ParentID: "u-sup", Prompt: "partial supervisor", Phase: "prep", Status: api.LegStatusPending},
			},
		},
		{
			name: "fan_out",
			spec: orchestration.TopologySpec{
				Pattern:       orchestration.TopologyFanOut,
				Task:          "partial fan_out",
				WorkspaceMode: orchestration.WorkspaceShared,
				FanOut: &orchestration.FanOutSpec{
					ProfileID: "path-explorer",
					Subtasks:  []string{"one", "two"},
				},
			},
			seedUnits: []orchestration.TopologyUnit{
				{ID: "u-0", WorkID: "subtask-0", AgentType: "path-explorer", Prompt: "one", Phase: "prep", Status: api.LegStatusPending},
				{ID: "u-1", WorkID: "subtask-1", AgentType: "path-explorer", Prompt: "two", Phase: "prep", Status: api.LegStatusPending},
			},
		},
		{
			name: "pack",
			spec: orchestration.TopologySpec{
				Pattern:       orchestration.TopologyPack,
				Task:          "partial pack",
				WorkspaceMode: orchestration.WorkspaceShared,
				Pack: &orchestration.PackSpec{
					ProfileID: "path-explorer",
					Count:     2,
				},
			},
			seedUnits: []orchestration.TopologyUnit{
				{ID: "u-0", WorkID: "probe-0", AgentType: "path-explorer", Prompt: "partial pack", Phase: "prep", Status: api.LegStatusPending},
				{ID: "u-1", WorkID: "probe-1", AgentType: "path-explorer", Prompt: "partial pack", Phase: "prep", Status: api.LegStatusPending},
			},
		},
	}
}

func TestPartialBatchCreationRestartCreatesMissingWorkersForAllPatterns(t *testing.T) {
	for _, tc := range partialBatchCases() {
		for stopAfter := 1; stopAfter < len(tc.seedUnits); stopAfter++ {
			t.Run(fmt.Sprintf("%s/after_%d", tc.name, stopAfter), func(t *testing.T) {
				ctx := t.Context()
				f := newReworkFixture(t)
				run, err := f.wfMgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
					WorkflowID: "rework-flow", WorkflowVersion: "1.0.0",
				})
				testutil.FailErr(t, "start run", err)

				// Pre-create only the first stopAfter units to simulate a crash mid-CreateBatch.
				initialRuntime := workertopology.New(f.records, f.queue, f.tasks)
				initialRuntime.Coordination = admissiontest.Allow()
				_, createdSeed, err := initialRuntime.CreateBatch(ctx, orchestration.TopologyBatch{
					SessionID:       f.sess.ID,
					ProjectID:       f.sess.ProjectID,
					WorkspacePath:   f.dir,
					Task:            tc.spec.Task,
					Pattern:         tc.spec.Pattern,
					Status:          orchestration.TopologyBatchActive,
					WorkflowID:      run.WorkflowID,
					WorkflowVersion: run.WorkflowVersion,
					WorkflowRunID:   run.ID,
				}, tc.seedUnits[:stopAfter])
				testutil.FailErr(t, "seed partial batch", err)

				// Fresh runtime + orchestrator simulates restart.
				restartedRuntime := workertopology.New(f.records, f.queue, f.tasks)
				restartedRuntime.Coordination = admissiontest.Allow()
				var mu sync.Mutex
				dispatchedByWorkID := map[string]int{}
				var createdLater []orchestration.TopologyUnit
				w := &supervisorPauseWorkers{
					TopologyWorkers: restartedRuntime,
					onCreate: func(_ context.Context, _ orchestration.TopologyBatch, units []orchestration.TopologyUnit) error {
						mu.Lock()
						createdLater = append(createdLater, units...)
						mu.Unlock()
						return nil
					},
					onDispatch: func(dCtx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
						u, uErr := restartedRuntime.GetUnit(dCtx, batchID, unitID)
						if uErr != nil {
							return nil, uErr
						}
						mu.Lock()
						dispatchedByWorkID[u.WorkID]++
						mu.Unlock()
						return workertopologytest.DispatchAndSettle(dCtx, restartedRuntime, f.queue, f.tasks, batchID, unitID, api.WorkerResult{
							Status:           "complete",
							Summary:          u.WorkID + " done",
							CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete},
						})
					},
				}
				agentReg := orchestration.NewMemoryAgentRegistry()
				testutil.FailErr(t, "load agent registry", orchestration.LoadRequiredAgentRegistry(ctx, agentReg))
				orch := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
					Workers: w,
					Agents:  agentReg,
					Workflows: &orchestration.WorkflowRunLifecycle{
						Runs:     f.wfMgr.Store.Runs,
						Starts:   f.wfMgr.Starts,
						Controls: f.wfMgr.Controls,
						Policy:   f.wfMgr.Policy,
						Topology: f.wfMgr.Phases,
					},
				})

				req := orchestration.RunRequest{
					SessionID: f.sess.ID,
					Topology:  tc.spec,
					Input: map[string]any{
						"project_id":       f.sess.ProjectID,
						"project_dir":      f.dir,
						"workflow_run_id":  run.ID,
						"workflow_id":      run.WorkflowID,
						"workflow_version": run.WorkflowVersion,
					},
				}
				_, err = orch.Run(ctx, req)
				testutil.FailErr(t, "run after partial batch creation", err)

				for _, seed := range tc.seedUnits {
					if dispatchedByWorkID[seed.WorkID] != 1 {
						t.Fatalf("work key %q dispatched %d times, want 1 (all=%v)", seed.WorkID, dispatchedByWorkID[seed.WorkID], dispatchedByWorkID)
					}
				}
				if tc.name == "supervisor" {
					supStoredID := createdSeed[0].ID
					for _, later := range createdLater {
						if later.ParentID != supStoredID {
							t.Fatalf("later supervisor worker %q ParentID = %q, want stored supervisor ID %q", later.WorkID, later.ParentID, supStoredID)
						}
					}
				}
			})
		}
	}
}

const supervisorWorkflowYAML = `
id: sup-flow
version: 1.0.0
name: Supervisor Flow
topology: sup-topo
phases:
  - id: coordinate
    activity_label: Coordinate
    bind_topology_stage: supervisor
    complete_when: topology_stage_complete
    next: done
  - id: done
    activity_label: Done
    terminal: true
controls:
  phase_advance: host
`

const supervisorTopologyYAML = `
id: sup-topo
pattern: supervisor
supervisor:
  strategy: sequential
  profile_ids:
    - path-explorer
    - code-reviewer
`

func TestSupervisorBoundWorkflowPhaseAdvancesStraightAndAcrossRestart(t *testing.T) {
	for _, withRestart := range []bool{false, true} {
		name := "straight"
		if withRestart {
			name = "restart"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			sqlDB := testdbfixture.Open(t, "sup-flow-"+name+".db")
			dir := t.TempDir()
			testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

			sessStore := store.NewSQL(sqlDB)
			sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)

			manifest, err := workflowdef.ParseManifestYAML([]byte(supervisorWorkflowYAML))
			testutil.FailErr(t, "parse supervisor workflow", err)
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

			wfUnitID := extpacks.WorkflowUnitIDPrefix + "sup-flow"
			topoUnitID := extpacks.TopologyUnitID("sup-topo")
			cat := &extpacks.EffectiveCatalog{
				Loaded: map[string]extpacks.UnitEffective{
					wfUnitID: {
						ID: wfUnitID, Kind: extpacks.KindRootForUnitID(wfUnitID), WinnerPackID: "test",
						Content: []byte(supervisorWorkflowYAML), Status: extpacks.UnitStatusLoaded,
						Contributions: []extpacks.UnitContribution{{PackID: "test", Path: extpacks.OnDisk("workflows/sup-flow/workflow.yaml"), Content: []byte(supervisorWorkflowYAML)}},
					},
					topoUnitID: {
						ID: topoUnitID, Kind: extpacks.KindRootForUnitID(topoUnitID), WinnerPackID: "test",
						Content: []byte(supervisorTopologyYAML), Status: extpacks.UnitStatusLoaded,
						Contributions: []extpacks.UnitContribution{{PackID: "test", Path: extpacks.OnDisk("workflows/_topologies/sup-topo.yaml"), Content: []byte(supervisorTopologyYAML)}},
					},
				},
			}

			run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
				WorkflowID: "sup-flow", WorkflowVersion: "1.0.0",
			})
			testutil.FailErr(t, "start sup-flow", err)

			var mu sync.Mutex
			dispatchCount := map[string]int{}
			pauseOnce := withRestart
			before, stop := context.WithCancel(ctx)
			defer stop()

			newOrch := func() *orchestration.OrchestratorImpl {
				topoRuntime := workertopology.New(records, services.Queue, services.Tasks)
				topoRuntime.Coordination = admissiontest.Allow()
				w := &supervisorPauseWorkers{
					TopologyWorkers: topoRuntime,
					onDispatch: func(dCtx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
						u, uErr := topoRuntime.GetUnit(dCtx, batchID, unitID)
						if uErr != nil {
							return nil, uErr
						}
						mu.Lock()
						dispatchCount[u.WorkID]++
						mu.Unlock()
						settled, sErr := workertopologytest.DispatchAndSettle(dCtx, topoRuntime, services.Queue, services.Tasks, batchID, unitID, api.WorkerResult{
							Status:           "complete",
							Summary:          u.WorkID + " finished",
							CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete},
						})
						if sErr != nil {
							return nil, sErr
						}
						if pauseOnce && u.WorkID == "Supervisor" {
							pauseOnce = false
							if _, pErr := wfMgr.Controls.Pause(dCtx, run.ID, "paused mid-supervisor"); pErr != nil {
								return nil, pErr
							}
							stop()
						}
						return settled, nil
					},
				}
				agentReg := orchestration.NewMemoryAgentRegistry()
				testutil.FailErr(t, "load agent registry", orchestration.LoadRequiredAgentRegistry(ctx, agentReg))
				return orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
					Workers: w,
					Agents:  agentReg,
					Catalog: func() (*extpacks.EffectiveCatalog, error) { return cat, nil },
					Workflows: &orchestration.WorkflowRunLifecycle{
						Runs:     wfMgr.Store.Runs,
						Starts:   wfMgr.Starts,
						Controls: wfMgr.Controls,
						Policy:   wfMgr.Policy,
						Topology: wfMgr.Phases,
					},
				})
			}

			req := orchestration.RunRequest{
				SessionID:       sess.ID,
				WorkflowID:      "sup-flow",
				WorkflowVersion: "1.0.0",
				Input: map[string]any{
					"project_id":       sess.ProjectID,
					"project_dir":      dir,
					"workflow_run_id":  run.ID,
					"workflow_id":      run.WorkflowID,
					"workflow_version": run.WorkflowVersion,
				},
			}

			if withRestart {
				_, err = newOrch().Run(before, req)
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("first run before restart err = %v, want cancellation", err)
				}
				_, err = wfMgr.Controls.Resume(ctx, run.ID)
				testutil.FailErr(t, "resume before restart", err)
			}

			_, err = newOrch().Run(ctx, req)
			testutil.FailErr(t, "run supervisor workflow to completion", err)

			finalRun, err := wfMgr.Store.Runs.Get(ctx, run.ID)
			testutil.FailErr(t, "get final run", err)
			if finalRun.CurrentPhase != "done" || finalRun.Status != api.WorkflowRunStatusComplete {
				t.Fatalf("final run = (%q, %q), want (done, complete)", finalRun.CurrentPhase, finalRun.Status)
			}
			if dispatchCount["Supervisor"] != 1 || dispatchCount["code-reviewer"] != 1 {
				t.Fatalf("dispatch counts = %v, want each worker started once", dispatchCount)
			}
		})
	}
}
