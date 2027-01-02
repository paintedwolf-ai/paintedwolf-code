package workflowadmin_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/testutil/workertopologytest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workertopology"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowinputs "github.com/lycaon/lycaon/internal/workflow/inputs"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type reentryPatternCase struct {
	name            string
	stage           string
	topologyYAML    string
	workersPerVisit int
}

var allFourReentryPatterns = []reentryPatternCase{
	{
		name:  "pipeline",
		stage: "work",
		topologyYAML: `id: reentry-pipeline
pattern: pipeline
pipeline:
  stages:
    - name: work
      label: Work
      profile: implementer
`,
		workersPerVisit: 1,
	},
	{
		name:  "fan_out",
		stage: orchestration.TopologyBindStageFanOut,
		topologyYAML: `id: reentry-fanout
pattern: fan_out
task: "fanout work"
fan_out:
  profile: implementer
  subtasks:
    - "subtask-a"
    - "subtask-b"
`,
		workersPerVisit: 2,
	},
	{
		name:  "pack",
		stage: orchestration.TopologyBindStagePack,
		topologyYAML: `id: reentry-pack
pattern: pack
task: "pack work"
pack:
  profile: implementer
  count: 2
`,
		workersPerVisit: 2,
	},
	{
		name:  "supervisor",
		stage: orchestration.TopologyBindStageSupervisor,
		topologyYAML: `id: reentry-supervisor
pattern: supervisor
task: "supervisor work"
supervisor:
  profile_ids:
    - implementer
    - repo-researcher
  strategy: parallel
`,
		workersPerVisit: 2,
	},
}

func customPatternCatalog(t *testing.T, wfID, topoID, wfYAML, topoYAML string) *extpacks.EffectiveCatalog {
	t.Helper()
	base := extpackstest.StockCatalog(t)
	cloned := *base
	cloned.Loaded = maps.Clone(base.Loaded)
	wfUnitID := extpacks.WorkflowUnitIDPrefix + wfID
	topoUnitID := extpacks.TopologyUnitID(topoID)
	cloned.Loaded[wfUnitID] = extpacks.UnitEffective{
		ID: wfUnitID, Kind: extpacks.KindRootForUnitID(wfUnitID), WinnerPackID: "test",
		Content: []byte(wfYAML), Status: extpacks.UnitStatusLoaded,
		Contributions: []extpacks.UnitContribution{{PackID: "test", Path: extpacks.OnDisk("workflows/" + wfID + "/workflow.yaml"), Content: []byte(wfYAML)}},
	}
	cloned.Loaded[topoUnitID] = extpacks.UnitEffective{
		ID: topoUnitID, Kind: extpacks.KindRootForUnitID(topoUnitID), WinnerPackID: "test",
		Content: []byte(topoYAML), Status: extpacks.UnitStatusLoaded,
		Contributions: []extpacks.UnitContribution{{PackID: "test", Path: extpacks.OnDisk("workflows/_topologies/" + topoID + ".yaml"), Content: []byte(topoYAML)}},
	}
	return &cloned
}

type hookTopologyWorkers struct {
	orchestration.TopologyWorkers
	onDispatch func(ctx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error)
}

func (h *hookTopologyWorkers) DispatchUnit(ctx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
	return h.onDispatch(ctx, batchID, unitID)
}

type hookRecordTopology struct {
	inner           *workflowphases.Service
	beforeRecord    func(ctx context.Context, runID string)
	afterRecord     func(ctx context.Context, runID string)
	mu              sync.Mutex
	advanceEntryIDs []int64
}

func (h *hookRecordTopology) RecordTopologyStages(ctx context.Context, runID string, outputs map[string]string, workerIDs map[string][]string, designForkCriterion string) error {
	if h.beforeRecord != nil {
		h.beforeRecord(ctx, runID)
	}
	err := h.inner.RecordTopologyStages(ctx, runID, outputs, workerIDs, designForkCriterion)
	if err == nil && h.afterRecord != nil {
		h.afterRecord(ctx, runID)
	}
	return err
}

func (h *hookRecordTopology) TryAutoAdvanceWithEntry(ctx context.Context, runID string) (*wire.WorkflowRun, int64, error) {
	run, entryID, err := h.inner.TryAutoAdvanceWithEntry(ctx, runID)
	if err == nil && entryID != 0 {
		h.mu.Lock()
		h.advanceEntryIDs = append(h.advanceEntryIDs, entryID)
		h.mu.Unlock()
	}
	return run, entryID, err
}

func TestAllFourTopologyPatternsSurvivePhaseReentry(t *testing.T) {
	for _, tc := range allFourReentryPatterns {
		for _, timing := range []string{"while_running", "before_recording", "after_recording"} {
			t.Run(tc.name+"/"+timing, func(t *testing.T) {
				runReentryPatternCase(t, tc, timing)
			})
		}
	}
}

func reentryWorkflowYAML(wfID, name, topoID, stage string) string {
	return fmt.Sprintf(`id: %s
version: 1.0.0
name: Reentry %s
topology: %s
phases:
  - id: work
    activity_label: Working
    bind_topology_stage: %s
    complete_when: topology_stage_complete
    next: review
    transitions:
      - id: leave
        label: Leave
        to: review
        actors: [human]
  - id: review
    activity_label: Reviewing
    transitions:
      - id: rework
        label: Rework
        to: work
        actors: [human]
controls:
  phase_advance: host
`, wfID, name, topoID, stage)
}

func runReentryPatternCase(t *testing.T, tc reentryPatternCase, timing string) {
	t.Helper()
	wfID := "reentry-" + tc.name
	topoID := "reentry-" + tc.name
	if tc.name == "fan_out" {
		topoID = "reentry-fanout"
	}
	wfYAML := reentryWorkflowYAML(wfID, tc.name, topoID, tc.stage)

	cat := customPatternCatalog(t, wfID, topoID, wfYAML, tc.topologyYAML)
	prevActive := extpacks.Active()
	extpacks.SetActive(cat)
	t.Cleanup(func() { extpacks.SetActive(prevActive) })

	manifest, err := workflowdef.ParseManifestYAML([]byte(wfYAML))
	testutil.FailErr(t, "parse workflow manifest", err)

	f := newRoutesFixture(t, nil)
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	wfMgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		wfID + "@1.0.0": workflowdef.FinalizeManifest(manifest),
	})
	condReg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	wfMgr.SetConditionRegistry(condReg)

	sess, err := f.sessions.Sessions.Create(ctx, wire.CreateSessionRequest{ProjectID: f.project.ID, Posture: wire.SessionPostureOrchestrate}, f.project.ID)
	testutil.FailErr(t, "CreateForProject", err)

	sqlDB := f.sessions.DB()
	records := workerrecords.New(sqlDB)
	services := worker.NewSQLServices(sqlDB, 10)
	queue, tasks := services.Queue, services.Tasks
	queue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: wfMgr.Policy, Tasks: wfMgr.Fanout})
	topoRuntime := workertopology.New(records, queue, tasks)
	topoRuntime.Coordination = admissiontest.Allow()

	wfMgr.Phases.PhaseEnterHook = func(enterCtx context.Context, rc *workflowphases.RunContext, def workflowdef.PhaseDef) error {
		if rc == nil || rc.IsRunStart() || !def.TopologyBound() {
			return nil
		}
		if cur, getErr := wfMgr.Store.Runs.Get(enterCtx, rc.RunID); getErr == nil && cur != nil {
			cur.CurrentPhase = rc.Phase
			f.handler.Topology.StartOrchestratedTopologyForRun(enterCtx, rc.SessionID, cur)
		}
		return nil
	}

	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: wfID, WorkflowVersion: "1.0.0", Request: "test reentry",
	})
	testutil.FailErr(t, "StartHuman", err)

	var (
		reenterOnce   sync.Once
		reentered     atomic.Bool
		mu            sync.Mutex
		dispatchCount = map[string]int{}
	)

	triggerReentry := func() {
		reenterOnce.Do(func() {
			_, err := wfMgr.Phases.FireTransition(ctx, run.ID, "leave", workflowdef.TransitionActorHuman)
			testutil.FailErr(t, "fire leave", err)
			_, err = wfMgr.Phases.FireTransition(ctx, run.ID, "rework", workflowdef.TransitionActorHuman)
			testutil.FailErr(t, "fire rework", err)
			reentered.Store(true)
		})
	}

	workersHook := &hookTopologyWorkers{
		TopologyWorkers: topoRuntime,
		onDispatch: func(dCtx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
			mu.Lock()
			defer mu.Unlock()
			dispatchCount[unitID]++
			visitTag := "visit-1"
			if reentered.Load() {
				visitTag = "visit-2"
			}
			// Dispatch and claim first so the worker has an admitted round and is actually running.
			unit, err := topoRuntime.DispatchUnit(dCtx, batchID, unitID)
			if err != nil {
				return nil, err
			}
			task, ok := tasks.Get(unit.JobID)
			if !ok || task == nil {
				return nil, fmt.Errorf("dispatched job %q missing", unit.JobID)
			}
			claimed, err := queue.ClaimNext(ctx, worker.ClaimRequest{
				ProjectID:       task.ProjectID,
				ClaimedBy:       "topology-fixture",
				ExecutionTarget: wire.ExecutionTargetLocal,
			})
			if err != nil {
				return nil, err
			}
			if timing == "while_running" && visitTag == "visit-1" {
				triggerReentry()
			}
			if claimed != nil {
				_, _ = queue.Complete(ctx, claimed, wire.WorkerResult{
					Status:           "complete",
					Summary:          fmt.Sprintf("%s:%s", visitTag, claimed.ID),
					CompletionReport: &wire.WorkerCompletionReport{LegStatus: wire.CompletionLegStatusComplete},
				})
			}
			return topoRuntime.GetUnit(dCtx, batchID, unitID)
		},
	}

	topoHook := &hookRecordTopology{inner: wfMgr.Phases}
	if timing == "before_recording" {
		topoHook.beforeRecord = func(_ context.Context, _ string) {
			triggerReentry()
		}
	}
	if timing == "after_recording" {
		topoHook.afterRecord = func(_ context.Context, _ string) {
			triggerReentry()
		}
	}

	agentReg := orchestration.NewMemoryAgentRegistry()
	testutil.FailErr(t, "load agent registry", orchestration.LoadRequiredAgentRegistry(ctx, agentReg))
	f.handler.Topology.Orchestrator = orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
		Workers: workersHook,
		Agents:  agentReg,
		Workflows: &orchestration.WorkflowRunLifecycle{
			Runs: wfMgr.Store.Runs, Starts: wfMgr.Starts, Controls: wfMgr.Controls, Policy: wfMgr.Policy, Topology: topoHook,
		},
		Catalog: func() (*extpacks.EffectiveCatalog, error) { return cat, nil },
	})

	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, run)

	assertReviewHoldsVisit2Result(t, wfMgr, topoHook, run.ID, tc, timing, &reentered)
	assertVisit2WorkersDispatchedOnce(t, records, run.ID, tc.workersPerVisit, &mu, dispatchCount)
}

// assertReviewHoldsVisit2Result waits for review and checks the output and wake of the second visit.
func assertReviewHoldsVisit2Result(t *testing.T, wfMgr *workflow.RunManager, topoHook *hookRecordTopology, runID string, tc reentryPatternCase, timing string, reentered *atomic.Bool) {
	t.Helper()
	ctx := t.Context()
	testutil.WaitFor(t, "reentered "+tc.name+" advances to review with visit-2 result", func() bool {
		cur, getErr := wfMgr.Store.Runs.Get(ctx, runID)
		if getErr != nil || cur == nil {
			return false
		}
		if cur.Status == wire.WorkflowRunStatusFailed {
			t.Fatalf("run failed on %s/%s reentry", tc.name, timing)
		}
		return cur.Status == wire.WorkflowRunStatusRunning && cur.CurrentPhase == "review" && reentered.Load()
	})

	vars, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, runID)
	testutil.FailErr(t, "get final vars", err)
	if out := runstate.TopologyStageOutput(vars, tc.stage); !strings.Contains(out, "visit-2:") {
		t.Fatalf("final stage output = %q, want visit-2 result", out)
	}
	curRun, err := wfMgr.Store.Runs.Get(ctx, runID)
	testutil.FailErr(t, "get final run", err)
	finalWake := runstate.PhaseWakeFromVars(vars, curRun)
	if finalWake.EntryID <= 0 {
		t.Fatalf("expected stamped phase_wake entry ID on final review phase, got %+v", finalWake)
	}
	// The database shows the phase before the advance has returned its entry ID.
	testutil.WaitFor(t, "advance returns the entry ID of the final review", func() bool {
		topoHook.mu.Lock()
		defer topoHook.mu.Unlock()
		return slices.Contains(topoHook.advanceEntryIDs, finalWake.EntryID)
	})
}

func assertVisit2WorkersDispatchedOnce(t *testing.T, records *workerrecords.Store, runID string, want int, mu *sync.Mutex, dispatchCount map[string]int) {
	t.Helper()
	allWorkers, err := records.ByWorkflowRun(t.Context(), runID)
	testutil.FailErr(t, "list workers after reentry", err)
	openWorkers := 0
	mu.Lock()
	defer mu.Unlock()
	for _, w := range allWorkers {
		if w.ClosedReason == "" {
			openWorkers++
			if dispatchCount[w.ID] != 1 {
				t.Fatalf("visit-2 worker %s dispatched %d times, want 1", w.ID, dispatchCount[w.ID])
			}
		}
	}
	if openWorkers != want {
		t.Fatalf("visit-2 open workers = %d, want %d", openWorkers, want)
	}
}

func TestRecordTopologyStagesRequiresWorkerIDsAndRejectsClosedWorkers(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	sqlDB := f.sessions.DB()

	run, err := wfMgr.Starts.StartHuman(ctx, f.sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check worker ids",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	// Missing worker IDs must be rejected without writing.
	if err := wfMgr.Phases.RecordTopologyStages(ctx, run.ID, map[string]string{"hunt_races": "ok"}, nil, ""); err == nil {
		t.Fatal("expected RecordTopologyStages with nil workerIDs to fail")
	}
	if err := wfMgr.Phases.RecordTopologyStages(ctx, run.ID, map[string]string{"hunt_races": "ok"}, map[string][]string{"hunt_races": {}}, ""); err == nil {
		t.Fatal("expected RecordTopologyStages with empty workerIDs slice to fail")
	}

	// If any worker in a multi-worker pattern is closed, nothing is recorded.
	records := workerrecords.New(sqlDB)
	actor := workerrecords.Actor{SessionID: f.sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: "test"}
	w1, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "op-w1"}, workerrecords.WorkerSpec{
		Name: "w1", AgentType: "implementer", ScopeMode: "read", WorkflowRunID: run.ID, WorkflowPhase: "hunt", WorkflowWorkID: "k1",
	})
	testutil.FailErr(t, "create w1", err)
	w2, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "op-w2"}, workerrecords.WorkerSpec{
		Name: "w2", AgentType: "implementer", ScopeMode: "read", WorkflowRunID: run.ID, WorkflowPhase: "hunt", WorkflowWorkID: "k2",
	})
	testutil.FailErr(t, "create w2", err)
	_, err = records.Close(ctx, actor, workerrecords.Op{ID: "op-close-w2"}, w2.WorkerID, "superseded")
	testutil.FailErr(t, "close w2", err)

	before, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get run before", err)
	for _, table := range []string{"sessions", "workers"} {
		_, err := sqlDB.ExecContext(ctx, "ALTER TABLE "+table+" RENAME TO unreadable")
		testutil.FailErr(t, "hide "+table, err)
		err = wfMgr.Phases.RecordTopologyStages(ctx, run.ID, map[string]string{"hunt_races": "result"}, map[string][]string{"hunt_races": {w1.WorkerID}}, "")
		var held *runstate.NotWrittenError
		if !errors.As(err, &held) {
			t.Fatalf("stage with unreadable %s = %v", table, err)
		}
		_, err = sqlDB.ExecContext(ctx, "ALTER TABLE unreadable RENAME TO "+table)
		testutil.FailErr(t, "restore "+table, err)
	}
	testutil.FailErr(t, "record with one closed worker", wfMgr.Phases.RecordTopologyStages(
		ctx, run.ID,
		map[string]string{"hunt_races": "stale"},
		map[string][]string{"hunt_races": {w1.WorkerID, w2.WorkerID}},
		"",
	))
	after, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get run after", err)
	if after.Revision != before.Revision {
		t.Fatalf("closed worker stage record bumped revision %d -> %d", before.Revision, after.Revision)
	}
	vars, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "get vars after", err)
	if runstate.TopologyStageComplete(vars, "hunt_races") {
		t.Fatal("stage with one closed worker was marked complete")
	}
}

func TestUndeliveredBoundStageStartsAtMostOnceMore(t *testing.T) {
	const wfID = "undelivered-bound-stage"
	const topoID = "undelivered-pack"
	const wfYAML = `id: undelivered-bound-stage
version: 1.0.0
name: Undelivered bound stage
topology: undelivered-pack
phases:
  - id: work
    activity_label: Working
    bind_parallel_group: [pack, never_delivered]
    complete_when: parallel_stages_complete
    next: done
  - id: done
    activity_label: Done
    terminal: true
controls:
  phase_advance: host
`
	const topoYAML = `id: undelivered-pack
pattern: pack
task: "pack work"
pack:
  profile: implementer
  count: 1
`
	cat := customPatternCatalog(t, wfID, topoID, wfYAML, topoYAML)
	prevActive := extpacks.Active()
	extpacks.SetActive(cat)
	t.Cleanup(func() { extpacks.SetActive(prevActive) })

	manifest, err := workflowdef.ParseManifestYAML([]byte(wfYAML))
	testutil.FailErr(t, "parse manifest", err)

	f := newRoutesFixture(t, nil)
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	wfMgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		wfID + "@1.0.0": workflowdef.FinalizeManifest(manifest),
	})
	condReg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
	wfMgr.SetConditionRegistry(condReg)

	sess, err := f.sessions.Sessions.Create(ctx, wire.CreateSessionRequest{ProjectID: f.project.ID, Posture: wire.SessionPostureOrchestrate}, f.project.ID)
	testutil.FailErr(t, "CreateForProject", err)

	sqlDB := f.sessions.DB()
	records := workerrecords.New(sqlDB)
	services := worker.NewSQLServices(sqlDB, 10)
	queue, tasks := services.Queue, services.Tasks
	queue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: wfMgr.Policy, Tasks: wfMgr.Fanout})
	topoRuntime := workertopology.New(records, queue, tasks)
	topoRuntime.Coordination = admissiontest.Allow()

	workersHook := &hookTopologyWorkers{
		TopologyWorkers: topoRuntime,
		onDispatch: func(dCtx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
			return workertopologytest.DispatchAndSettle(dCtx, topoRuntime, queue, tasks, batchID, unitID, wire.WorkerResult{
				Status: "complete", Summary: "pack-done",
				CompletionReport: &wire.WorkerCompletionReport{LegStatus: wire.CompletionLegStatusComplete},
			})
		},
	}

	agentReg := orchestration.NewMemoryAgentRegistry()
	testutil.FailErr(t, "load agent registry", orchestration.LoadRequiredAgentRegistry(ctx, agentReg))
	inner := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
		Workers: workersHook,
		Agents:  agentReg,
		Workflows: &orchestration.WorkflowRunLifecycle{
			Runs:     wfMgr.Store.Runs,
			Starts:   wfMgr.Starts,
			Controls: wfMgr.Controls,
			Policy:   wfMgr.Policy,
			Topology: wfMgr.Phases,
		},
		Catalog: func() (*extpacks.EffectiveCatalog, error) { return cat, nil },
	})

	var runCalls atomic.Int32
	f.handler.Topology.Orchestrator = runFuncOrchestrator{
		Orchestrator: inner,
		run: func(runCtx context.Context, req orchestration.RunRequest) (*orchestration.RunResult, error) {
			runCalls.Add(1)
			return inner.Run(runCtx, req)
		},
	}

	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: wfID, WorkflowVersion: "1.0.0", Request: "check no loop",
	})
	testutil.FailErr(t, "StartHuman", err)

	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, run)

	testutil.WaitFor(t, "pack stage recorded", func() bool {
		cur, curErr := wfMgr.Store.Runs.Get(ctx, run.ID)
		if curErr == nil && cur != nil && cur.Status == wire.WorkflowRunStatusFailed {
			t.Fatalf("run failed unexpectedly in TestUndeliveredBoundStageStartsAtMostOnceMore")
		}
		vars, getErr := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
		return getErr == nil && runstate.TopologyStageComplete(vars, orchestration.TopologyBindStagePack)
	})
	// Wait for the background topology runner to exit, then verify it did not loop.
	testutil.FailErr(t, "wait for runner loop exit", f.server.WaitForBackground(ctx))
	if got := runCalls.Load(); got > 2 {
		t.Fatalf("orchestrator Run called %d times for undelivered bound stage, want <= 2", got)
	}
}

func TestRestoredBatchGetsRequestFieldsOnNewRuntimeForAllFourPatterns(t *testing.T) {
	for _, tc := range allFourReentryPatterns {
		for _, dropOne := range []bool{false, true} {
			mode := "all_present"
			if dropOne {
				mode = "one_missing"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				wfID := "restore-" + tc.name
				topoID := "reentry-" + tc.name
				if tc.name == "fan_out" {
					topoID = "reentry-fanout"
				}
				wfYAML := fmt.Sprintf(`id: %s
version: 1.0.0
name: Restore %s
topology: %s
phases:
  - id: work
    activity_label: Working
    bind_topology_stage: %s
    complete_when: topology_stage_complete
    next: done
  - id: done
    activity_label: Done
    terminal: true
controls:
  phase_advance: host
`, wfID, tc.name, topoID, tc.stage)

				cat := customPatternCatalog(t, wfID, topoID, wfYAML, tc.topologyYAML)
				prevActive := extpacks.Active()
				extpacks.SetActive(cat)
				t.Cleanup(func() { extpacks.SetActive(prevActive) })

				manifest, err := workflowdef.ParseManifestYAML([]byte(wfYAML))
				testutil.FailErr(t, "parse workflow manifest", err)

				f := newRoutesFixture(t, nil)
				ctx := t.Context()
				wfMgr := f.handler.RunControl.Workflows
				wfMgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
					wfID + "@1.0.0": workflowdef.FinalizeManifest(manifest),
				})
				condReg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
				testutil.FailErr(t, "conditions.NewDefaultRegistry", err)
				wfMgr.SetConditionRegistry(condReg)

				sess, err := f.sessions.Sessions.Create(ctx, wire.CreateSessionRequest{ProjectID: f.project.ID, Posture: wire.SessionPostureOrchestrate}, f.project.ID)
				testutil.FailErr(t, "CreateForProject", err)

				sqlDB := f.sessions.DB()
				records := workerrecords.New(sqlDB)
				services := worker.NewSQLServices(sqlDB, 10)
				queue, tasks := services.Queue, services.Tasks
				queue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: wfMgr.Policy, Tasks: wfMgr.Fanout})

				run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
					WorkflowID: wfID, WorkflowVersion: "1.0.0", Request: "restore after restart",
				})
				testutil.FailErr(t, "StartHuman", err)

				// First runtime creates workers and stops before dispatching (simulating restart).
				firstRT := workertopology.New(records, queue, tasks)
				firstRT.Coordination = admissiontest.Allow()
				stopBeforeDispatch := &hookTopologyWorkers{
					TopologyWorkers: firstRT,
					onDispatch: func(_ context.Context, _, _ string) (*orchestration.TopologyUnit, error) {
						return nil, context.Canceled
					},
				}
				agentReg := orchestration.NewMemoryAgentRegistry()
				testutil.FailErr(t, "load agent registry", orchestration.LoadRequiredAgentRegistry(ctx, agentReg))
				orch1 := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
					Workers: stopBeforeDispatch,
					Agents:  agentReg,
					Workflows: &orchestration.WorkflowRunLifecycle{
						Runs: wfMgr.Store.Runs, Starts: wfMgr.Starts, Controls: wfMgr.Controls, Policy: wfMgr.Policy, Topology: wfMgr.Phases,
					},
					Catalog: func() (*extpacks.EffectiveCatalog, error) { return cat, nil },
				})
				req := orchestration.RunRequest{
					SessionID: sess.ID, WorkflowID: wfID, WorkflowVersion: "1.0.0",
					Input: map[string]any{
						"project_id": sess.ProjectID, "project_dir": sess.WorkspacePath,
						"workflow_run_id": run.ID, "workflow_id": run.WorkflowID, "workflow_version": run.WorkflowVersion,
					},
				}
				if _, run1Err := orch1.Run(ctx, req); run1Err == nil {
					t.Fatal("expected first orch1.Run to stop before dispatch")
				}

				storedBefore, listErr := records.ByWorkflowRun(ctx, run.ID)
				testutil.FailErr(t, "list stored workers before restart", listErr)
				if len(storedBefore) == 0 {
					t.Fatal("expected at least one worker created before restart")
				}
				storedIDs := make(map[string]bool, len(storedBefore))
				for _, rec := range storedBefore {
					storedIDs[rec.ID] = true
				}
				if dropOne {
					_, delErr := sqlDB.ExecContext(ctx, `DELETE FROM workers WHERE id = ?`, storedBefore[len(storedBefore)-1].ID)
					testutil.FailErr(t, "delete one worker to simulate partial creation", delErr)
				}

				// New runtime after restart with empty in-memory batches map and real queue.
				freshRT := workertopology.New(records, queue, tasks)
				freshRT.Coordination = admissiontest.Allow()
				var checkedPaths []string
				var dispatchedWorkerIDs []string
				var mu sync.Mutex
				freshWorkers := &hookTopologyWorkers{
					TopologyWorkers: freshRT,
					onDispatch: func(dCtx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
						mu.Lock()
						defer mu.Unlock()
						u, dErr := workertopologytest.DispatchAndSettle(dCtx, freshRT, queue, tasks, batchID, unitID, wire.WorkerResult{
							Status: "complete", Summary: "restored-ok",
							CompletionReport: &wire.WorkerCompletionReport{LegStatus: wire.CompletionLegStatusComplete},
						})
						if dErr != nil {
							return nil, dErr
						}
						job, ok := tasks.Get(u.JobID)
						if !ok || job == nil {
							return nil, fmt.Errorf("dispatched job %q missing", u.JobID)
						}
						checkedPaths = append(checkedPaths, job.WorkspacePath)
						dispatchedWorkerIDs = append(dispatchedWorkerIDs, u.WorkerID)
						return u, nil
					},
				}
				orch2 := orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
					Workers: freshWorkers,
					Agents:  agentReg,
					Workflows: &orchestration.WorkflowRunLifecycle{
						Runs: wfMgr.Store.Runs, Starts: wfMgr.Starts, Controls: wfMgr.Controls, Policy: wfMgr.Policy, Topology: wfMgr.Phases,
					},
					Catalog: func() (*extpacks.EffectiveCatalog, error) { return cat, nil },
				})
				_, err = orch2.Run(ctx, req)
				testutil.FailErr(t, "run on fresh runtime after restart", err)

				if len(checkedPaths) == 0 {
					t.Fatal("expected at least one dispatched write-scope worker on fresh runtime")
				}
				for _, p := range checkedPaths {
					if p != sess.WorkspacePath {
						t.Fatalf("dispatched job WorkspacePath = %q, want %q", p, sess.WorkspacePath)
					}
				}
				if !dropOne {
					for _, wid := range dispatchedWorkerIDs {
						if !storedIDs[wid] {
							t.Fatalf("restart created new worker %q instead of reusing stored workers %v", wid, storedIDs)
						}
					}
				}
			})
		}
	}
}

type failingSessionStore struct {
	requestscope.Sessions
	err error
}

func (s failingSessionStore) Get(context.Context, string) (*wire.Session, error) {
	return nil, s.err
}

type failingRunsRepo struct {
	runstate.RunsRepository
	err error
}

func (r failingRunsRepo) Get(context.Context, string) (*wire.WorkflowRun, error) {
	return nil, r.err
}

func (r failingRunsRepo) GetScaffoldVars(context.Context, string) (map[string]any, error) {
	return nil, r.err
}

type recordingLogHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *recordingLogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordingLogHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, r.Clone())
	h.mu.Unlock()
	return nil
}

func (h *recordingLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordingLogHandler) WithGroup(string) slog.Handler      { return h }

func (h *recordingLogHandler) countMessage(level slog.Level, msg string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.Level == level && r.Message == msg {
			n++
		}
	}
	return n
}

func TestStartRequestedWhileMarkHeldRestartsEvenIfFrontDoorReadsFail(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	run, err := wfMgr.Starts.StartHuman(ctx, f.sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "mark restart test",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	var calls atomic.Int32
	secondStarted := make(chan struct{})
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	f.handler.Topology.Orchestrator = runFuncOrchestrator{
		Orchestrator: f.handler.Topology.Orchestrator,
		run: func(_ context.Context, _ orchestration.RunRequest) (*orchestration.RunResult, error) {
			n := calls.Add(1)
			if n == 1 {
				close(firstEntered)
				<-releaseFirst
				return &orchestration.RunResult{}, nil
			}
			if n == 2 {
				close(secondStarted)
			}
			return &orchestration.RunResult{}, nil
		},
	}

	// Start 1 acquires the active mark.
	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, f.sess.ID, run)
	<-firstEntered

	// Request a second start while the mark is held, then break BOTH front-door reads
	// (TopologyRequestReady and SessionStore.Get) so only an in-place loop can run it.
	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, f.sess.ID, run)
	origRequests := f.handler.Topology.Requests
	origSessions := f.handler.Topology.SessionStore
	f.handler.Topology.Requests = &workflowinputs.Requests{Runs: failingRunsRepo{err: errors.New("topology request read failed")}}
	f.handler.Topology.SessionStore = failingSessionStore{Sessions: origSessions, err: errors.New("session read failed")}
	close(releaseFirst)

	select {
	case <-secondStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for mark-remembered restart")
	}
	testutil.FailErr(t, "wait for runner loop exit", f.server.WaitForBackground(ctx))
	if got := calls.Load(); got != 2 {
		t.Fatalf("orchestrator calls = %d, want 2 (1 initial + 1 remembered start, none afterwards)", got)
	}

	// Restore front-door readers: when no start is requested while the mark is held,
	// releasing it starts nothing.
	f.handler.Topology.Requests = origRequests
	f.handler.Topology.SessionStore = origSessions
	calls.Store(0)
	f.handler.Topology.Orchestrator = runFuncOrchestrator{
		Orchestrator: f.handler.Topology.Orchestrator,
		run: func(_ context.Context, _ orchestration.RunRequest) (*orchestration.RunResult, error) {
			calls.Add(1)
			return &orchestration.RunResult{}, nil
		},
	}
	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, f.sess.ID, run)
	testutil.FailErr(t, "wait for single runner exit", f.server.WaitForBackground(ctx))
	if got := calls.Load(); got != 1 {
		t.Fatalf("orchestrator calls without concurrent start = %d, want 1", got)
	}
}

func TestBugbashTriageFailureWakesChatAndLogsError(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows

	var logCapture recordingLogHandler
	origLogger := slog.Default()
	slog.SetDefault(slog.New(&logCapture))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	loopDeps := loopwake.LoopDeps{}
	f.handler.Topology.Sessions.Coordinator.Runtime = coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps { return loopDeps },
	})
	loop := f.handler.Topology.Sessions.Coordinator.Runtime.CoordinatorLoop()
	loop.Waits.ParkForHostObligation(ctx, f.sess.ID)

	// Wire the real phase-entry hook so entering triage from hunt remembers a start
	// on the active topology mark.
	wfMgr.Phases.PhaseEnterHook = func(enterCtx context.Context, rc *workflowphases.RunContext, _ workflowdef.PhaseDef) error {
		if rc == nil {
			return nil
		}
		current, getErr := wfMgr.Store.Runs.Get(enterCtx, rc.RunID)
		if getErr != nil || current == nil {
			return getErr
		}
		f.handler.Topology.StartOrchestratedTopologyForRun(enterCtx, rc.SessionID, current)
		return nil
	}

	run, err := wfMgr.Starts.StartHuman(ctx, f.sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "triage fails",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	// Run the real bugbash 1.1.1 pipeline: hunt completes and advances into triage
	// (firing PhaseEnterHook which remembers a start on the active mark), then triage fails.
	origSettle := f.rec.dispatchAndSettle
	f.rec.dispatchAndSettle = func(dCtx context.Context, batchID, unitID string, res wire.WorkerResult) (*orchestration.TopologyUnit, error) {
		if unit, getErr := f.rec.GetUnit(dCtx, batchID, unitID); getErr == nil && unit != nil && unit.WorkID == "triage" {
			res = wire.WorkerResult{Status: "failed", Summary: "triage worker failed"}
		}
		return origSettle(dCtx, batchID, unitID, res)
	}

	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, f.sess.ID, run)
	testutil.FailErr(t, "wait for failed bugbash runner", f.server.WaitForBackground(ctx))

	cur, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get failed run", err)
	if cur.Status != wire.WorkflowRunStatusFailed {
		t.Fatalf("run status = %q, want failed", cur.Status)
	}
	if _, armed := loop.Waits.ActiveSleepRecord(f.sess.ID); armed {
		t.Fatal("coordinator remained parked after triage failure")
	}
	if got := logCapture.countMessage(slog.LevelError, "topology settlement failed"); got != 1 {
		t.Fatalf("error log count for 'topology settlement failed' = %d, want 1", got)
	}
}

func TestUpdateUnitOnClosedWorkerReturnsErrTopologyUnitNotFound(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	sqlDB := f.sessions.DB()
	records := workerrecords.New(sqlDB)
	services := worker.NewSQLServices(sqlDB, 4)
	rt := workertopology.New(records, services.Queue, services.Tasks)
	rt.Coordination = admissiontest.Allow()

	run, err := wfMgr.Starts.StartHuman(ctx, f.sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "update closed worker",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID: f.sess.ID, ProjectID: f.project.ID, WorkflowRunID: run.ID,
	}, []orchestration.TopologyUnit{{
		WorkID: "triage", AgentType: "implementer", Prompt: "initial prompt", Phase: "triage",
	}})
	testutil.FailErr(t, "CreateBatch", err)

	// Read the unit, then close its worker before UpdateUnit updates its prompt.
	unit, err := rt.GetUnit(ctx, batch.ID, units[0].ID)
	testutil.FailErr(t, "GetUnit", err)
	actor := workerrecords.Actor{SessionID: f.sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: "test"}
	_, err = records.Close(ctx, actor, workerrecords.Op{ID: "close-before-update"}, unit.WorkerID, workerrecords.CloseSuperseded)
	testutil.FailErr(t, "close worker before UpdateUnit", err)

	unit.Prompt = "updated prompt from InputFrom"
	err = rt.UpdateUnit(ctx, "update-after-close", batch.ID, *unit)
	if !errors.Is(err, orchestration.ErrTopologyUnitNotFound) {
		t.Fatalf("UpdateUnit on closed worker err = %v, want errors.Is(ErrTopologyUnitNotFound)", err)
	}
}
