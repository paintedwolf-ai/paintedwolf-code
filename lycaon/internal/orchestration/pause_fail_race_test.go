package orchestration_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/workertopologytest"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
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
	ctx := t.Context()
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

	makeOrch := func() *orchestration.OrchestratorImpl {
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
					Status:  "complete",
					Summary: u.WorkID + " summary",
				})
				if sErr != nil {
					return nil, sErr
				}
				if pauseAfterFirst && u.WorkID == "Supervisor" {
					pauseAfterFirst = false
					if _, pErr := f.wfMgr.Controls.Pause(dCtx, run.ID, "paused after supervisor finished"); pErr != nil {
						return nil, pErr
					}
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

	// 1. Run creates the supervisor batch, pauses before first worker dispatch.
	orch1 := makeOrch()
	_, err = orch1.Run(ctx, req)
	if _, ok := runstate.IsNotRunnable(err); !ok {
		t.Fatalf("first run err = %v, want NotRunnableError", err)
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
	orch2 := makeOrch()
	_, err = orch2.Run(ctx, req)
	if _, ok := runstate.IsNotRunnable(err); !ok {
		t.Fatalf("second run err = %v, want NotRunnableError", err)
	}
	if dispatchCounts[initialIDs[0]] != 1 || dispatchCounts[initialIDs[1]] != 0 {
		t.Fatalf("after first worker pause dispatches = %v, want [1, 0]", dispatchCounts)
	}

	// 3. Resume after second simulated restart:
	//    Supervisor is NOT re-dispatched, worker 2 runs once, both results count.
	_, err = f.wfMgr.Controls.Resume(ctx, run.ID)
	testutil.FailErr(t, "resume after first worker pause", err)
	orch3 := makeOrch()
	res, err := orch3.Run(ctx, req)
	testutil.FailErr(t, "final supervisor run", err)
	if dispatchCounts[initialIDs[0]] != 1 || dispatchCounts[initialIDs[1]] != 1 {
		t.Fatalf("final dispatch counts = %v, want each worker started once", dispatchCounts)
	}
	if res.StageOutputs["path-explorer"] != "Supervisor summary" || res.StageOutputs["code-reviewer"] != "code-reviewer summary" {
		t.Fatalf("unexpected supervisor outputs: %+v", res.StageOutputs)
	}
}
