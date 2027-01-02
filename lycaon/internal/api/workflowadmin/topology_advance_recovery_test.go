package workflowadmin_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/api/workflowadmin"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/testutil/workertopologytest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workertopology"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type recordingTopologyWorkers struct {
	orchestration.TopologyWorkers
	dispatchAndSettle func(context.Context, string, string, wire.WorkerResult) (*orchestration.TopologyUnit, error)
	dispatchMu        sync.Mutex
	mu                sync.Mutex
	order             []string
}

func (r *recordingTopologyWorkers) DispatchUnit(ctx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
	unit, err := r.GetUnit(ctx, batchID, unitID)
	if err != nil {
		return nil, err
	}
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	settled, err := r.dispatchAndSettle(ctx, batchID, unitID, wire.WorkerResult{
		Status:           "complete",
		Summary:          "output:" + unit.WorkID,
		CompletionReport: &wire.WorkerCompletionReport{LegStatus: wire.CompletionLegStatusComplete},
	})
	if err == nil {
		r.mu.Lock()
		r.order = append(r.order, unit.WorkID)
		r.mu.Unlock()
	}
	return settled, err
}

func (r *recordingTopologyWorkers) dispatched() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.order))
	copy(out, r.order)
	return out
}

type failOnceAdvanceTopology struct {
	inner           *workflowphases.Service
	mu              sync.Mutex
	failNextAdvance error
	recordCalls     int
}

func (f *failOnceAdvanceTopology) RecordTopologyStages(ctx context.Context, runID string, outputs map[string]string, workerIDs map[string][]string, designForkCriterion string) error {
	f.mu.Lock()
	f.recordCalls++
	f.mu.Unlock()
	return f.inner.RecordTopologyStages(ctx, runID, outputs, workerIDs, designForkCriterion)
}

func (f *failOnceAdvanceTopology) TryAutoAdvanceWithEntry(ctx context.Context, runID string) (*wire.WorkflowRun, int64, error) {
	f.mu.Lock()
	err := f.failNextAdvance
	f.failNextAdvance = nil
	f.mu.Unlock()
	if err != nil {
		run, getErr := f.inner.Runs.Get(ctx, runID)
		if getErr != nil {
			return nil, 0, errors.Join(err, getErr)
		}
		var entryID int64
		if run != nil {
			vars, varsErr := f.inner.Runs.GetScaffoldVars(ctx, run.ID)
			if varsErr != nil {
				return run, 0, errors.Join(err, varsErr)
			}
			entryID = runstate.PhaseWakeFromVars(vars, run).EntryID
		}
		return run, entryID, err
	}
	return f.inner.TryAutoAdvanceWithEntry(ctx, runID)
}

type noHumanApproval struct{}

func (noHumanApproval) HumanApprovalAwaiting(context.Context, string) (bool, error) {
	return false, nil
}

type topologyAdvanceFixture struct {
	*routesFixture
	sess  *wire.Session
	rec   *recordingTopologyWorkers
	queue worker.WorkerQueue
}

// waitPastTriage waits until the run has left hunt and triage. The host can
// advance expand within milliseconds, so a poll may never see that phase. The
// run then stays in approve, which waits for a person.
func (f *topologyAdvanceFixture) waitPastTriage(t *testing.T, what, runID string) {
	t.Helper()
	testutil.WaitFor(t, what, func() bool {
		cur, err := f.handler.RunControl.Workflows.Store.Runs.Get(t.Context(), runID)
		return err == nil && cur != nil && (cur.CurrentPhase == "expand" || cur.CurrentPhase == "approve")
	})
}

func newTopologyAdvanceFixture(t *testing.T, rawErrText string) *topologyAdvanceFixture {
	t.Helper()
	f := newRoutesFixture(t, nil)
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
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

	rec := &recordingTopologyWorkers{
		TopologyWorkers: topoRuntime,
		dispatchAndSettle: func(ctx context.Context, batchID, unitID string, result wire.WorkerResult) (*orchestration.TopologyUnit, error) {
			return workertopologytest.DispatchAndSettle(ctx, topoRuntime, queue, tasks, batchID, unitID, result)
		},
	}

	var failErr error
	if rawErrText != "" {
		failErr = errors.New(rawErrText)
	}
	spyTopo := &failOnceAdvanceTopology{
		inner:           wfMgr.Phases,
		failNextAdvance: failErr,
	}

	stock := extpackstest.StockCatalog(t)
	agentReg := orchestration.NewMemoryAgentRegistry()
	testutil.FailErr(t, "load agent registry", orchestration.LoadRequiredAgentRegistry(ctx, agentReg))

	f.handler.Topology.Orchestrator = orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
		Workers: rec,
		Agents:  agentReg,
		Workflows: &orchestration.WorkflowRunLifecycle{
			Runs:     wfMgr.Store.Runs,
			Starts:   wfMgr.Starts,
			Controls: wfMgr.Controls,
			Policy:   wfMgr.Policy,
			Topology: spyTopo,
		},
		Catalog: func() (*extpacks.EffectiveCatalog, error) { return stock, nil },
	})
	return &topologyAdvanceFixture{routesFixture: f, sess: sess, rec: rec, queue: queue}
}

func reconstructTopologyServicesForRestart(t *testing.T, prev *topologyAdvanceFixture, rec *recordingTopologyWorkers) (*workflow.RunManager, *workflowadmin.Topology) {
	t.Helper()
	ctx := t.Context()
	fresh := reconstructRoutesFixtureOnSameDB(t, prev.routesFixture)
	wfMgr := fresh.handler.RunControl.Workflows
	condReg, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "conditions.NewDefaultRegistry on restart", err)
	wfMgr.SetConditionRegistry(condReg)

	sqlDB := fresh.sessions.DB()
	records := workerrecords.New(sqlDB)
	services := worker.NewSQLServices(sqlDB, 10)
	queue, tasks := services.Queue, services.Tasks
	queue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: wfMgr.Policy, Tasks: wfMgr.Fanout})
	topoRuntime := workertopology.New(records, queue, tasks)
	topoRuntime.Coordination = admissiontest.Allow()

	rec.TopologyWorkers = topoRuntime
	rec.dispatchAndSettle = func(dCtx context.Context, batchID, unitID string, result wire.WorkerResult) (*orchestration.TopologyUnit, error) {
		return workertopologytest.DispatchAndSettle(dCtx, topoRuntime, queue, tasks, batchID, unitID, result)
	}

	stock := extpackstest.StockCatalog(t)
	agentReg := orchestration.NewMemoryAgentRegistry()
	testutil.FailErr(t, "load agent registry on restart", orchestration.LoadRequiredAgentRegistry(ctx, agentReg))

	fresh.handler.Topology.Orchestrator = orchestration.NewOrchestratorImpl(orchestration.OrchestratorDeps{
		Workers: rec,
		Agents:  agentReg,
		Workflows: &orchestration.WorkflowRunLifecycle{
			Runs:     wfMgr.Store.Runs,
			Starts:   wfMgr.Starts,
			Controls: wfMgr.Controls,
			Policy:   wfMgr.Policy,
			Topology: wfMgr.Phases,
		},
		Catalog: func() (*extpacks.EffectiveCatalog, error) { return stock, nil },
	})
	return wfMgr, fresh.handler.Topology
}

func TestBugbashWaveAdvanceFailureWakesCoordinatorAndContinuesToTriage(t *testing.T) {
	rawErrText := "synthetic-secret-storage-failure-xyz"
	f := newTopologyAdvanceFixture(t, rawErrText)
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess
	rec := f.rec

	var (
		mu             sync.Mutex
		informedAnchor anchor.ID
		informedEnv    anchor.Envelope
		turnWake       anchor.ID
		turnHeldPhase  string
		turnErr        error
		turnDone       = make(chan struct{})
	)

	loopDeps := loopwake.LoopDeps{
		GetSession: f.sessions.Sessions.Get,
		Limits: func(context.Context, *wire.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		IsCoordinatorSession: func(_ context.Context, s *wire.Session) bool {
			return s != nil && !s.IsWorkerChild()
		},
		ParentWorkerReading: func(_ context.Context, s *wire.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{CoordinatorSessionID: s.ID, Known: true}, nil
		},
		WorkflowSource: &loopwake.WorkflowDomains{
			Runs:        wfMgr.Store.Runs,
			Approvals:   noHumanApproval{},
			Obligations: wfMgr.Obligations,
		},
		HostWakeActionable: loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
			GetMessages:   f.sessions.Transcript.GetMessages,
			ActiveRun:     wfMgr.Store.Runs.ActiveBySession,
			ActiveRunVars: wfMgr.Store.Runs.GetScaffoldVars,
		}),
		QueueInform: func(informCtx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) {
			mu.Lock()
			informedAnchor = inform
			informedEnv = env
			mu.Unlock()
			f.handler.Topology.Sessions.Coordinator.Guidance.Emit(informCtx, sessionID, inform, env)
		},
		RunPrompt: func(promptCtx context.Context, in loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			defer close(turnDone)
			phase := ""
			if in.Env.AdvanceHeld != nil {
				phase = in.Env.AdvanceHeld.PhaseID
			}
			mu.Lock()
			turnWake = in.Wake
			turnHeldPhase = phase
			mu.Unlock()

			// Ordinary coordinator advance moves hunt -> triage and starts triage's pipeline.
			active, err := wfMgr.Store.Runs.ActiveBySession(promptCtx, in.SessionID)
			if err == nil && active != nil {
				_, err = wfMgr.Phases.Advance(promptCtx, active.ID)
			}
			mu.Lock()
			turnErr = err
			mu.Unlock()
			return &promptresult.Result{}, err
		},
	}
	f.handler.Topology.Sessions.Coordinator.Runtime = coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps { return loopDeps },
	})
	loop := f.handler.Topology.Sessions.Coordinator.Runtime.CoordinatorLoop()

	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	loop.Waits.ParkForHostObligation(ctx, sess.ID)
	recBefore, armedBefore := loop.Waits.ActiveSleepRecord(sess.ID)
	if !armedBefore || recBefore.Kind != loopwake.SleepHoldHostObligation {
		t.Fatalf("expected coordinator parked on host obligation before start, got armed=%v rec=%+v", armedBefore, recBefore)
	}

	// Mirror production PhaseEnterHook so advancing to triage starts its pipeline.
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

	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, run)

	select {
	case <-turnDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for awakened coordinator turn (dispatched=%v)", rec.dispatched())
	}

	mu.Lock()
	gotInform, gotEnv, gotWake, gotHeldPhase, gotTurnErr := informedAnchor, informedEnv, turnWake, turnHeldPhase, turnErr
	mu.Unlock()
	testutil.FailErr(t, "coordinator advance after wake", gotTurnErr)
	if gotWake != anchor.PhaseAdvanced || gotInform != anchor.PhaseAdvanced {
		t.Fatalf("wake/inform = %q/%q, want %q", gotWake, gotInform, anchor.PhaseAdvanced)
	}
	if gotHeldPhase != "hunt" {
		t.Fatalf("advance_held_phase = %q, want hunt", gotHeldPhase)
	}
	if gotEnv.AdvanceHeld == nil || gotEnv.AdvanceHeld.PhaseID != "hunt" {
		t.Fatalf("informed held phase = %+v, want hunt", gotEnv.AdvanceHeld)
	}
	for _, v := range gotEnv.Vars {
		if s, ok := v.(string); ok && strings.Contains(s, rawErrText) {
			t.Fatalf("raw error text leaked into wake envelope: %q", s)
		}
	}

	// Wait for triage pipeline (started by PhaseEnterHook on advance) to finish and move to expand.
	f.waitPastTriage(t, "triage pipeline completes and advances run to expand", run.ID)

	vars, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "get final scaffold vars", err)
	for _, stage := range []string{"hunt_correctness", "hunt_edges", "hunt_races", "triage"} {
		if !runstate.TopologyStageComplete(vars, stage) {
			t.Fatalf("stage %s missing from topology_stages: %v", stage, vars["topology_stages"])
		}
	}
	if got := rec.dispatched(); len(got) != 4 {
		t.Fatalf("dispatched stages = %d (%v), want 4 (hunt must not re-run)", len(got), got)
	}
}

type failingOrchestrator struct {
	orchestration.Orchestrator
	fail func(context.Context, string) error
	err  error
}

func (f failingOrchestrator) Run(ctx context.Context, req orchestration.RunRequest) (*orchestration.RunResult, error) {
	if runID, _ := req.Input["workflow_run_id"].(string); f.fail != nil && runID != "" {
		_ = f.fail(ctx, runID)
	}
	return nil, f.err
}

func TestNonAdvanceTopologyFailureUnparksWithoutAdvanceHeldNudge(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess

	f.handler.Topology.Orchestrator = failingOrchestrator{
		Orchestrator: f.handler.Topology.Orchestrator,
		fail: func(failCtx context.Context, runID string) error {
			_, err := wfMgr.Controls.Fail(failCtx, runID, wire.WorkflowFailure{
				Code: orchestration.RunFailureCodeExecution, Message: "stage execution failed", Phase: "hunt",
			})
			return err
		},
		err: errors.New("stage dispatch failed"),
	}

	var (
		mu       sync.Mutex
		nudged   bool
		prompted bool
	)
	loopDeps := loopwake.LoopDeps{
		GetSession: f.sessions.Sessions.Get,
		Limits: func(context.Context, *wire.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		IsCoordinatorSession: func(_ context.Context, s *wire.Session) bool {
			return s != nil && !s.IsWorkerChild()
		},
		ParentWorkerReading: func(_ context.Context, s *wire.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{CoordinatorSessionID: s.ID, Known: true}, nil
		},
		WorkflowSource: &loopwake.WorkflowDomains{
			Runs:        wfMgr.Store.Runs,
			Approvals:   noHumanApproval{},
			Obligations: wfMgr.Obligations,
		},
		HostWakeActionable: loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
			GetMessages:   f.sessions.Transcript.GetMessages,
			ActiveRun:     wfMgr.Store.Runs.ActiveBySession,
			ActiveRunVars: wfMgr.Store.Runs.GetScaffoldVars,
		}),
		QueueInform: func(context.Context, string, anchor.ID, anchor.Envelope) {
			mu.Lock()
			nudged = true
			mu.Unlock()
		},
		RunPrompt: func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			mu.Lock()
			prompted = true
			mu.Unlock()
			return &promptresult.Result{}, nil
		},
	}
	f.handler.Topology.Sessions.Coordinator.Runtime = coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps { return loopDeps },
	})
	loop := f.handler.Topology.Sessions.Coordinator.Runtime.CoordinatorLoop()

	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	loop.Waits.ParkForHostObligation(ctx, sess.ID)
	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, run)

	testutil.WaitFor(t, "non-advance failure marks run failed and unparks coordinator", func() bool {
		cur, getErr := wfMgr.Store.Runs.Get(ctx, run.ID)
		if getErr != nil || cur == nil || cur.Status != wire.WorkflowRunStatusFailed {
			return false
		}
		_, armed := loop.Waits.ActiveSleepRecord(sess.ID)
		return !armed
	})

	mu.Lock()
	gotNudged, gotPrompted := nudged, prompted
	mu.Unlock()
	if gotNudged || gotPrompted {
		t.Fatalf("non-advance topology failure triggered wake: nudged=%v prompted=%v, want false/false", gotNudged, gotPrompted)
	}
}

func TestCommittedAdvanceWithFailingEntryHookStartsNextPhaseWithoutAdvanceHeldNudge(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess
	rec := f.rec

	// No failure on TryAutoAdvance itself; instead PhaseEnterHook fails once when entering triage.
	var (
		mu          sync.Mutex
		failedOnce  bool
		nudged      bool
		prompted    bool
		hookStarted int
	)
	wfMgr.Phases.PhaseEnterHook = func(enterCtx context.Context, rc *workflowphases.RunContext, phase workflowdef.PhaseDef) error {
		if rc == nil || phase.ID != "triage" {
			return nil
		}
		mu.Lock()
		if !failedOnce {
			failedOnce = true
			mu.Unlock()
			return errors.New("transient entry hook failure")
		}
		hookStarted++
		mu.Unlock()
		current, getErr := wfMgr.Store.Runs.Get(enterCtx, rc.RunID)
		if getErr != nil || current == nil {
			return getErr
		}
		f.handler.Topology.StartOrchestratedTopologyForRun(enterCtx, rc.SessionID, current)
		return nil
	}

	loopDeps := loopwake.LoopDeps{
		GetSession: f.sessions.Sessions.Get,
		Limits: func(context.Context, *wire.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		IsCoordinatorSession: func(_ context.Context, s *wire.Session) bool {
			return s != nil && !s.IsWorkerChild()
		},
		ParentWorkerReading: func(_ context.Context, s *wire.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{CoordinatorSessionID: s.ID, Known: true}, nil
		},
		WorkflowSource: &loopwake.WorkflowDomains{
			Runs:        wfMgr.Store.Runs,
			Approvals:   noHumanApproval{},
			Obligations: wfMgr.Obligations,
		},
		HostWakeActionable: loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
			GetMessages:   f.sessions.Transcript.GetMessages,
			ActiveRun:     wfMgr.Store.Runs.ActiveBySession,
			ActiveRunVars: wfMgr.Store.Runs.GetScaffoldVars,
		}),
		QueueInform: func(context.Context, string, anchor.ID, anchor.Envelope) {
			mu.Lock()
			nudged = true
			mu.Unlock()
		},
		RunPrompt: func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			mu.Lock()
			prompted = true
			mu.Unlock()
			return &promptresult.Result{}, nil
		},
	}
	f.handler.Topology.Sessions.Coordinator.Runtime = coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps { return loopDeps },
	})

	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, run)

	f.waitPastTriage(t, "triage pipeline runs after post-commit hook error and advances to expand", run.ID)

	mu.Lock()
	gotNudged, gotPrompted := nudged, prompted
	mu.Unlock()
	if gotNudged || gotPrompted {
		t.Fatalf("committed advance triggered advance_held_phase wake: nudged=%v prompted=%v, want false/false", gotNudged, gotPrompted)
	}
	if got := rec.dispatched(); len(got) != 4 {
		t.Fatalf("dispatched stages = %d (%v), want 4 (triage must run once)", len(got), got)
	}
}

func TestOldTopologyGoroutineExitDoesNotClearNewPipelineMark(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "transient-advance-err")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess

	secondStarted := make(chan struct{})
	releaseSecond := make(chan struct{})
	secondDone := make(chan struct{})
	firstExited := make(chan struct{})
	firstQuiescent := make(chan struct{})
	var quiescentOnce sync.Once
	var (
		mu                  sync.Mutex
		runCount            int
		triageCalls         int
		activeTriage        int
		maxConcurrentTriage int
	)
	inner := f.handler.Topology.Orchestrator
	// Wrap inner so hunt runs normally (and fails advance once), while triage blocks on releaseSecond.
	f.handler.Topology.Orchestrator = runFuncOrchestrator{
		Orchestrator: inner,
		run: func(runCtx context.Context, req orchestration.RunRequest) (*orchestration.RunResult, error) {
			mu.Lock()
			runCount++
			call := runCount
			mu.Unlock()
			if call == 1 {
				return inner.Run(runCtx, req)
			}
			mu.Lock()
			triageCalls++
			tc := triageCalls
			activeTriage++
			if activeTriage > maxConcurrentTriage {
				maxConcurrentTriage = activeTriage
			}
			mu.Unlock()
			defer func() {
				mu.Lock()
				activeTriage--
				mu.Unlock()
			}()
			if tc == 1 {
				defer close(secondDone)
				close(secondStarted)
				<-releaseSecond
			}
			return &orchestration.RunResult{}, nil
		},
	}

	loopDeps := loopwake.LoopDeps{
		GetSession: f.sessions.Sessions.Get,
		Limits: func(context.Context, *wire.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		IsCoordinatorSession: func(_ context.Context, s *wire.Session) bool {
			return s != nil && !s.IsWorkerChild()
		},
		ParentWorkerReading: func(_ context.Context, s *wire.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{CoordinatorSessionID: s.ID, Known: true}, nil
		},
		WorkflowSource: &loopwake.WorkflowDomains{
			Runs:        wfMgr.Store.Runs,
			Approvals:   noHumanApproval{},
			Obligations: wfMgr.Obligations,
		},
		HostWakeActionable: loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
			GetMessages:   f.sessions.Transcript.GetMessages,
			ActiveRun:     wfMgr.Store.Runs.ActiveBySession,
			ActiveRunVars: wfMgr.Store.Runs.GetScaffoldVars,
		}),
		QueueInform: func(informCtx context.Context, _ string, _ anchor.ID, _ anchor.Envelope) {
			// Start the second pipeline synchronously BEFORE the first goroutine returns and runs its defer.
			active, err := wfMgr.Store.Runs.ActiveBySession(informCtx, sess.ID)
			if err == nil && active != nil {
				advanced, advErr := wfMgr.Phases.Advance(informCtx, active.ID)
				if advErr == nil && advanced != nil {
					f.handler.Topology.StartOrchestratedTopologyForRun(informCtx, sess.ID, advanced)
					<-secondStarted
				}
			}
			close(firstExited)
		},
		OnLoopQuiescent: func(context.Context, string) {
			quiescentOnce.Do(func() { close(firstQuiescent) })
		},
		RunPrompt: func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			return &promptresult.Result{}, nil
		},
	}
	f.handler.Topology.Sessions.Coordinator.Runtime = coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps { return loopDeps },
	})

	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, run)

	select {
	case <-firstExited:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first goroutine wake and second pipeline start")
	}
	select {
	case <-firstQuiescent:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first goroutine wake to settle")
	}
	current, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload triage run", err)
	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, current)
	// While the second pipeline still holds its mark, no third goroutine may start concurrently.
	mu.Lock()
	gotWhileHeld := triageCalls
	mu.Unlock()
	if gotWhileHeld != 1 {
		t.Fatalf("concurrent triage pipeline invocations while mark held = %d, want 1 (first goroutine defer must not clear second mark)", gotWhileHeld)
	}
	close(releaseSecond)
	select {
	case <-secondDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for second pipeline to complete")
	}
	testutil.FailErr(t, "wait for background work", f.server.WaitForBackground(ctx))
	mu.Lock()
	gotMaxConcurrent := maxConcurrentTriage
	mu.Unlock()
	if gotMaxConcurrent != 1 {
		t.Fatalf("max concurrent triage pipeline invocations = %d, want 1", gotMaxConcurrent)
	}
}

type runFuncOrchestrator struct {
	orchestration.Orchestrator
	run func(context.Context, orchestration.RunRequest) (*orchestration.RunResult, error)
}

func (r runFuncOrchestrator) Run(ctx context.Context, req orchestration.RunRequest) (*orchestration.RunResult, error) {
	return r.run(ctx, req)
}

type failOnceInvokeSettlement struct {
	workflowphases.PhaseSettlement
	runs      runstate.RunsRepository
	mu        sync.Mutex
	failPhase string
	failed    bool
}

func (s *failOnceInvokeSettlement) ReconcileRunWithEntry(ctx context.Context, runID string) (*wire.WorkflowRun, int64, error) {
	run, _ := s.runs.Get(ctx, runID)
	s.mu.Lock()
	shouldFail := !s.failed && run != nil && run.CurrentPhase == s.failPhase
	if shouldFail {
		s.failed = true
	}
	s.mu.Unlock()
	if shouldFail {
		return nil, 0, errors.New("transient invoke child failure")
	}
	return s.PhaseSettlement.ReconcileRunWithEntry(ctx, runID)
}

func runNonPipelineEntryFailureScenario(t *testing.T, failKind string) {
	t.Helper()
	f := newTopologyAdvanceFixture(t, "")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess

	var (
		mu             sync.Mutex
		failedOnce     bool
		promptCount    int
		turnWake       anchor.ID
		turnHeldPhase  string
		informedHeld   bool
		promptFinished = make(chan struct{})
		quiescent      = make(chan struct{})
		promptOnce     sync.Once
		quiescentOnce  sync.Once
	)

	wfMgr.Phases.PhaseEnterHook = func(enterCtx context.Context, rc *workflowphases.RunContext, phase workflowdef.PhaseDef) error {
		if rc == nil {
			return nil
		}
		if phase.ID == "triage" {
			current, getErr := wfMgr.Store.Runs.Get(enterCtx, rc.RunID)
			if getErr != nil || current == nil {
				return getErr
			}
			f.handler.Topology.StartOrchestratedTopologyForRun(enterCtx, rc.SessionID, current)
			return nil
		}
		if failKind == "hook" && phase.ID == "expand" {
			mu.Lock()
			first := !failedOnce
			failedOnce = true
			mu.Unlock()
			if first {
				return errors.New("transient entry hook failure")
			}
		}
		return nil
	}
	if failKind == "invoke" {
		wfMgr.Phases.Settlement = &failOnceInvokeSettlement{
			PhaseSettlement: wfMgr.Phases.Settlement,
			runs:            wfMgr.Store.Runs,
			failPhase:       "expand",
		}
	}

	wfMgr.Children.EnsurePhaseWork = func(advCtx context.Context, run *wire.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if !req.NudgeCoordinator || run == nil || run.CurrentPhase != "expand" {
			return workflow.WakeOutcomeHeld, nil
		}
		loop := f.handler.Topology.Sessions.Coordinator.Runtime.CoordinatorLoop()
		_ = loop.Nudges.Nudge(advCtx, run.SessionID, anchor.PhaseAdvanced, "", "", anchor.Envelope{})
		return workflow.WakeOutcomeWoken, nil
	}

	loopDeps := loopwake.LoopDeps{
		GetSession: f.sessions.Sessions.Get,
		Limits: func(context.Context, *wire.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		IsCoordinatorSession: func(_ context.Context, s *wire.Session) bool {
			return s != nil && !s.IsWorkerChild()
		},
		ParentWorkerReading: func(_ context.Context, s *wire.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{CoordinatorSessionID: s.ID, Known: true}, nil
		},
		WorkflowSource: &loopwake.WorkflowDomains{
			Runs:        wfMgr.Store.Runs,
			Approvals:   noHumanApproval{},
			Obligations: wfMgr.Obligations,
		},
		HostWakeActionable: loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
			GetMessages:   f.sessions.Transcript.GetMessages,
			ActiveRun:     wfMgr.Store.Runs.ActiveBySession,
			ActiveRunVars: wfMgr.Store.Runs.GetScaffoldVars,
		}),
		QueueInform: func(_ context.Context, _ string, _ anchor.ID, env anchor.Envelope) {
			if env.AdvanceHeld != nil {
				mu.Lock()
				informedHeld = true
				mu.Unlock()
			}
		},
		OnLoopQuiescent: func(context.Context, string) {
			quiescentOnce.Do(func() { close(quiescent) })
		},
		RunPrompt: func(_ context.Context, in loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			phase := ""
			if in.Env.AdvanceHeld != nil {
				phase = in.Env.AdvanceHeld.PhaseID
			}
			mu.Lock()
			promptCount++
			turnWake = in.Wake
			turnHeldPhase = phase
			mu.Unlock()
			promptOnce.Do(func() { close(promptFinished) })
			return &promptresult.Result{}, nil
		},
	}
	f.handler.Topology.Sessions.Coordinator.Runtime = coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps { return loopDeps },
	})

	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, run)

	select {
	case <-promptFinished:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for agent turn on non-pipeline phase after entry failure")
	}
	select {
	case <-quiescent:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for coordinator loop to become quiescent")
	}

	cur, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload run", err)
	if cur.CurrentPhase != "expand" {
		t.Fatalf("current phase = %q, want expand", cur.CurrentPhase)
	}
	mu.Lock()
	gotPrompts, gotWake, gotHeld, gotInformedHeld := promptCount, turnWake, turnHeldPhase, informedHeld
	mu.Unlock()
	if gotPrompts != 1 {
		t.Fatalf("agent turn count = %d, want 1", gotPrompts)
	}
	if gotWake != anchor.PhaseAdvanced {
		t.Fatalf("turn wake = %q, want %q", gotWake, anchor.PhaseAdvanced)
	}
	if gotHeld != "" || gotInformedHeld {
		t.Fatalf("unexpected advance_held_phase note: turnHeld=%q informedHeld=%v", gotHeld, gotInformedHeld)
	}
}

func TestCommittedAdvanceToNonPipelinePhaseWithFailingEntryHookWakesAgentOnce(t *testing.T) {
	runNonPipelineEntryFailureScenario(t, "hook")
}

func TestCommittedAdvanceToNonPipelinePhaseWithFailingInvokeChildWakesAgentOnce(t *testing.T) {
	runNonPipelineEntryFailureScenario(t, "invoke")
}

func TestAdvanceHeldRestartWithUnreadWakeContinuesRun(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "transient-advance-err")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess
	rec := f.rec

	asked := make(chan struct{})
	var (
		mu        sync.Mutex
		prompted  bool
		askedOnce sync.Once
	)
	loopDeps := loopwake.LoopDeps{
		GetSession: f.sessions.Sessions.Get,
		Limits: func(context.Context, *wire.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		IsCoordinatorSession: func(_ context.Context, s *wire.Session) bool {
			return s != nil && !s.IsWorkerChild()
		},
		ParentWorkerReading: func(_ context.Context, s *wire.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{CoordinatorSessionID: s.ID, Known: true}, nil
		},
		WorkflowSource: &loopwake.WorkflowDomains{
			Runs:        wfMgr.Store.Runs,
			Approvals:   noHumanApproval{},
			Obligations: wfMgr.Obligations,
		},
		// The run can never be read, so the wake stays held.
		HostWakeActionable: loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
			GetMessages: f.sessions.Transcript.GetMessages,
			ActiveRun: func(context.Context, string) (*wire.WorkflowRun, error) {
				askedOnce.Do(func() { close(asked) })
				return nil, errors.New("persistent lookup failure")
			},
		}),
		RunPrompt: func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			mu.Lock()
			prompted = true
			mu.Unlock()
			return &promptresult.Result{}, nil
		},
	}
	f.handler.Topology.Sessions.Coordinator.Runtime = coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps { return loopDeps },
	})

	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, run)

	select {
	case <-asked:
	case <-time.After(10 * time.Second):
		t.Fatal("the held advance did not ask for the active run")
	}

	mu.Lock()
	gotPrompted := prompted
	mu.Unlock()
	if gotPrompted {
		t.Fatal("expected coordinator prompt to be skipped while ActiveRun lookup always failed")
	}
	heldRun, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get run while its wake is unread", err)
	if heldRun.CurrentPhase != "hunt" || heldRun.Status != wire.WorkflowRunStatusRunning {
		t.Fatalf("run with an unread wake = (%q, %q), want (hunt, running)", heldRun.CurrentPhase, heldRun.Status)
	}

	// Simulate a real restart: construct fresh workflow manager and topology handler over the same SQLite DB.
	restartedMgr, restartedTopo := reconstructTopologyServicesForRestart(t, f, rec)
	restartedMgr.Children.EnsurePhaseWork = func(recCtx context.Context, r *wire.WorkflowRun, _ workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if err := restartedTopo.StartOrchestratedTopologyForRun(recCtx, r.SessionID, r); err != nil {
			return workflow.WakeOutcomeError, err
		}
		return workflow.WakeOutcomeHeld, nil
	}
	testutil.FailErr(t, "RecoverOpenRuns with an unread wake", restartedMgr.Children.RecoverOpenRuns(ctx))
	f.waitPastTriage(t, "restarted run advances through triage to expand", run.ID)
	if got := rec.dispatched(); len(got) != 4 {
		t.Fatalf("dispatched stages after restart = %d (%v), want 4 (hunt not repeated, triage once)", len(got), got)
	}
}

func TestHeldWakeSuppressedWhenRunAdvancesAndReturnsBeforeDelivery(t *testing.T) {
	ctx := t.Context()
	f := newTopologyAdvanceFixture(t, "synthetic-advance-failure")
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess

	var (
		mu       sync.Mutex
		prompted bool
	)
	gate := make(chan struct{})
	wakeReached := make(chan struct{})
	var closeReached sync.Once
	delivered := make(chan struct{})
	var closeDelivered sync.Once

	actionable := loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
		GetMessages:   f.sessions.Transcript.GetMessages,
		ActiveRun:     wfMgr.Store.Runs.ActiveBySession,
		ActiveRunVars: wfMgr.Store.Runs.GetScaffoldVars,
	})
	loopDeps := loopwake.LoopDeps{
		GetSession: f.sessions.Sessions.Get,
		Limits: func(context.Context, *wire.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		IsCoordinatorSession: func(_ context.Context, s *wire.Session) bool {
			return s != nil && !s.IsWorkerChild()
		},
		ParentWorkerReading: func(_ context.Context, s *wire.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{CoordinatorSessionID: s.ID, Known: true}, nil
		},
		WorkflowSource: &loopwake.WorkflowDomains{
			Runs:        wfMgr.Store.Runs,
			Approvals:   noHumanApproval{},
			Obligations: wfMgr.Obligations,
		},
		HostWakeActionable: func(checkCtx context.Context, in loopwake.HostWakeActionableInput) (wire.WakeReason, error) {
			closeReached.Do(func() { close(wakeReached) })
			<-gate
			reason, err := actionable(checkCtx, in)
			closeDelivered.Do(func() { close(delivered) })
			return reason, err
		},
		RunPrompt: func(context.Context, loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			mu.Lock()
			prompted = true
			mu.Unlock()
			return &promptresult.Result{}, nil
		},
	}
	f.handler.Topology.Sessions.Coordinator.Runtime = coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps { return loopDeps },
	})

	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	// Start topology; hunt finishes and advance is held at revision R1, enqueuing a held wake.
	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, run)
	testutil.AwaitClosed(t, "held wake reached actionability check", wakeReached)

	// Before the held wake is checked, advance the run out of hunt AND re-enter
	// hunt under a newer entry ID so suppression must compare EntryID (not just phase).
	_, err = wfMgr.Phases.Advance(ctx, run.ID)
	testutil.FailErr(t, "advance out of hunt", err)
	advancedRun, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get advanced run", err)
	if advancedRun.Revision <= run.Revision {
		t.Fatalf("expected revision to advance beyond %d, got %d", run.Revision, advancedRun.Revision)
	}
	reenteredVars, err := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "get scaffold vars before re-entry", err)
	reentryID := advancedRun.Revision + 1
	reenteredVars = runstate.StampPhaseWake(reenteredVars, runstate.PhaseWakeRecord{
		EntryID:       reentryID,
		Kind:          runstate.PhaseWakeReenter,
		Phase:         "hunt",
		PreviousPhase: advancedRun.CurrentPhase,
		WakeOwed:      true,
	})
	testutil.FailErr(t, "stamp re-entered hunt phase_wake", wfMgr.Store.State.UpdateVars(ctx, advancedRun, f.workDir, reenteredVars))
	_, err = f.sessions.DB().ExecContext(ctx, `UPDATE workflow_runs SET current_phase = 'hunt', revision = ? WHERE id = ?`, reentryID, run.ID)
	testutil.FailErr(t, "move run back into hunt with new entry ID", err)

	close(gate)
	testutil.AwaitClosed(t, "delayed held wake evaluation", delivered)

	mu.Lock()
	gotPrompted := prompted
	mu.Unlock()
	if gotPrompted {
		t.Fatal("expected delayed held wake from earlier visit to be suppressed")
	}
}

type reenterBeforeMarkReleaseOrchestrator struct {
	orchestration.Orchestrator
	onFirstReturn func(context.Context)
	runs          int
	mu            sync.Mutex
	secondDone    chan struct{}
}

func (o *reenterBeforeMarkReleaseOrchestrator) Run(ctx context.Context, req orchestration.RunRequest) (*orchestration.RunResult, error) {
	o.mu.Lock()
	o.runs++
	n := o.runs
	o.mu.Unlock()
	if n == 2 {
		close(o.secondDone)
		return &orchestration.RunResult{}, nil
	}
	if n == 1 && o.onFirstReturn != nil {
		o.onFirstReturn(ctx)
	}
	return &orchestration.RunResult{}, nil
}

func TestStartOrchestratedTopologyRestartsWhenPhaseReenteredBeforeMarkRelease(t *testing.T) {
	ctx := t.Context()
	f := newTopologyAdvanceFixture(t, "")
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess

	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "reenter before mark release",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	secondDone := make(chan struct{})
	wrapper := &reenterBeforeMarkReleaseOrchestrator{
		Orchestrator: f.handler.Topology.Orchestrator,
		secondDone:   secondDone,
	}
	wrapper.onFirstReturn = func(rCtx context.Context) {
		// Advance into triage (bumping revision with an unrecorded bound stage)
		// and attempt StartOrchestratedTopologyForRun while the first run still
		// holds its active mark: that call returns silently, and the first run
		// must re-read after releaseMark and restart.
		sqlDB := f.sessions.DB()
		stageWorkers := make(map[string][]string, 3)
		for _, stage := range []string{"hunt_races", "hunt_correctness", "hunt_edges"} {
			wid := "w-" + run.ID + "-" + stage
			_, insErr := sqlDB.ExecContext(rCtx, `INSERT OR IGNORE INTO workers (id, project_id, session_id, name, agent_type, scope_mode, workflow_run_id, operation_id, created_at, updated_at) SELECT ?, project_id, session_id, ?, 'implementer', 'read', id, ?, created_at, updated_at FROM workflow_runs WHERE id = ?`, wid, wid, "op-"+wid, run.ID)
			testutil.FailErr(t, "seed worker "+stage, insErr)
			stageWorkers[stage] = []string{wid}
		}
		testutil.FailErr(t, "record hunt stages", wfMgr.Phases.RecordTopologyStages(rCtx, run.ID, map[string]string{
			"hunt_races":       "ok",
			"hunt_correctness": "ok",
			"hunt_edges":       "ok",
		}, stageWorkers, ""))
		_, advErr := wfMgr.Phases.TryAutoAdvance(rCtx, run.ID)
		testutil.FailErr(t, "advance hunt to triage", advErr)
		cur, getErr := wfMgr.Store.Runs.Get(rCtx, run.ID)
		testutil.FailErr(t, "get run in triage", getErr)
		f.handler.Topology.StartOrchestratedTopologyForRun(rCtx, sess.ID, cur)
	}
	f.handler.Topology.Orchestrator = wrapper

	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, run)

	select {
	case <-secondDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for StartOrchestratedTopologyForRun to restart after mark release")
	}
}
