package workflowadmin_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestPauseBetweenPipelineStepsPreservesPauseAndResumesOnce(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess
	rec := f.rec

	firstRunExited := make(chan struct{})
	var (
		pauseOnce     sync.Once
		firstExitOnce sync.Once
	)
	inner := f.handler.Topology.Orchestrator
	f.handler.Topology.Orchestrator = runFuncOrchestrator{
		Orchestrator: inner,
		run: func(runCtx context.Context, req orchestration.RunRequest) (*orchestration.RunResult, error) {
			res, err := inner.Run(runCtx, req)
			firstExitOnce.Do(func() { close(firstRunExited) })
			return res, err
		},
	}

	wfMgr.Phases.PhaseEnterHook = func(enterCtx context.Context, rc *workflowphases.RunContext, phase workflowdef.PhaseDef) error {
		if rc == nil || phase.ID != "triage" {
			return nil
		}
		pauseOnce.Do(func() {
			if _, err := wfMgr.Controls.Pause(enterCtx, rc.RunID, "pause before triage"); err != nil {
				t.Errorf("Pause run before triage: %v", err)
			}
		})
		return nil
	}
	wfMgr.Children.EnsurePhaseWork = func(resumeCtx context.Context, resumed *wire.WorkflowRun, _ workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if err := f.handler.Topology.StartOrchestratedTopologyForRun(resumeCtx, resumed.SessionID, resumed); err != nil {
			return workflow.WakeOutcomeError, err
		}
		return workflow.WakeOutcomeHeld, nil
	}

	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, run)

	select {
	case <-firstRunExited:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for paused pipeline goroutine to exit")
	}

	pausedRun, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get paused run", err)
	if pausedRun.Status != wire.WorkflowRunStatusPaused {
		t.Fatalf("run status after pause between steps = %q, want %q", pausedRun.Status, wire.WorkflowRunStatusPaused)
	}
	if pausedRun.CurrentPhase != "triage" {
		t.Fatalf("run phase after pause = %q, want triage", pausedRun.CurrentPhase)
	}
	if got := rec.dispatched(); len(got) != 3 {
		t.Fatalf("dispatched stages before resume = %d (%v), want 3 (only hunt)", len(got), got)
	}

	resumed, err := wfMgr.Controls.Resume(ctx, run.ID)
	testutil.FailErr(t, "Resume paused run", err)
	if resumed.Status != wire.WorkflowRunStatusRunning {
		t.Fatalf("resumed status = %q, want running", resumed.Status)
	}

	testutil.WaitFor(t, "triage completes after resume and advances to expand", func() bool {
		cur, getErr := wfMgr.Store.Runs.Get(ctx, run.ID)
		return getErr == nil && cur != nil && cur.CurrentPhase == "expand"
	})

	if got := rec.dispatched(); len(got) != 4 {
		t.Fatalf("dispatched stages after resume = %d (%v), want 4 (hunt not repeated, triage once)", len(got), got)
	}
}

func TestPauseWhilePipelineWaitsForPhasePreservesPauseAndResumes(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess
	rec := f.rec

	// Hold hunt's advance so triage waits in waitForWorkflowStagePhase while hunt is still current.
	waiting := make(chan struct{})
	firstRunExited := make(chan struct{})
	var (
		waitOnce      sync.Once
		firstExitOnce sync.Once
	)
	inner := f.handler.Topology.Orchestrator
	f.handler.Topology.Orchestrator = runFuncOrchestrator{
		Orchestrator: inner,
		run: func(runCtx context.Context, req orchestration.RunRequest) (*orchestration.RunResult, error) {
			res, err := inner.Run(runCtx, req)
			firstExitOnce.Do(func() { close(firstRunExited) })
			return res, err
		},
	}

	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	// Pause as the final hunt leg settles so triage hits waitForWorkflowStagePhase while paused.
	origDispatch := rec.dispatchAndSettle
	var mu sync.Mutex
	huntCount := 0
	rec.dispatchAndSettle = func(dCtx context.Context, batchID, unitID string, result wire.WorkerResult) (*orchestration.TopologyUnit, error) {
		unit, err := origDispatch(dCtx, batchID, unitID, result)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		huntCount++
		count := huntCount
		mu.Unlock()
		if count == 3 {
			// Pause right as the final hunt leg settles, before triage phase starts.
			waitOnce.Do(func() {
				_, _ = wfMgr.Controls.Pause(dCtx, run.ID, "pause while waiting for triage phase")
				close(waiting)
			})
		}
		return unit, nil
	}
	wfMgr.Phases.PhaseEnterHook = func(enterCtx context.Context, rc *workflowphases.RunContext, phase workflowdef.PhaseDef) error {
		if rc == nil || phase.ID != "triage" {
			return nil
		}
		current, getErr := wfMgr.Store.Runs.Get(enterCtx, rc.RunID)
		if getErr != nil || current == nil {
			return getErr
		}
		f.handler.Topology.StartOrchestratedTopologyForRun(enterCtx, rc.SessionID, current)
		return nil
	}
	wfMgr.Children.EnsurePhaseWork = func(resumeCtx context.Context, resumed *wire.WorkflowRun, _ workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if err := f.handler.Topology.StartOrchestratedTopologyForRun(resumeCtx, resumed.SessionID, resumed); err != nil {
			return workflow.WakeOutcomeError, err
		}
		return workflow.WakeOutcomeHeld, nil
	}

	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, run)

	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for pause during pipeline phase wait")
	}
	select {
	case <-firstRunExited:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for paused pipeline goroutine to exit")
	}

	pausedRun, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get paused run", err)
	if pausedRun.Status != wire.WorkflowRunStatusPaused {
		t.Fatalf("run status after pause during phase wait = %q, want %q", pausedRun.Status, wire.WorkflowRunStatusPaused)
	}

	resumed, err := wfMgr.Controls.Resume(ctx, run.ID)
	testutil.FailErr(t, "Resume paused run", err)
	if resumed.Status != wire.WorkflowRunStatusRunning {
		t.Fatalf("resumed status = %q, want running", resumed.Status)
	}

	testutil.WaitFor(t, "triage completes after resume from phase wait", func() bool {
		cur, getErr := wfMgr.Store.Runs.Get(ctx, run.ID)
		return getErr == nil && cur != nil && cur.CurrentPhase == "expand"
	})

	if got := rec.dispatched(); len(got) != 4 {
		t.Fatalf("dispatched stages after resume = %d (%v), want 4", len(got), got)
	}
}

func TestResumeBetweenPauseErrorAndMarkReleaseContinuesPipeline(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess
	rec := f.rec

	var (
		pauseOnce sync.Once
		resumedCh = make(chan struct{})
	)
	wfMgr.Phases.PhaseEnterHook = func(enterCtx context.Context, rc *workflowphases.RunContext, phase workflowdef.PhaseDef) error {
		if rc == nil || phase.ID != "triage" {
			return nil
		}
		pauseOnce.Do(func() {
			if _, err := wfMgr.Controls.Pause(enterCtx, rc.RunID, "pause before triage"); err != nil {
				t.Errorf("Pause run: %v", err)
			}
		})
		return nil
	}
	wfMgr.Children.EnsurePhaseWork = func(resumeCtx context.Context, resumed *wire.WorkflowRun, _ workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if err := f.handler.Topology.StartOrchestratedTopologyForRun(resumeCtx, resumed.SessionID, resumed); err != nil {
			return workflow.WakeOutcomeError, err
		}
		return workflow.WakeOutcomeHeld, nil
	}

	inner := f.handler.Topology.Orchestrator
	var callNum int
	var mu sync.Mutex
	f.handler.Topology.Orchestrator = runFuncOrchestrator{
		Orchestrator: inner,
		run: func(runCtx context.Context, req orchestration.RunRequest) (*orchestration.RunResult, error) {
			mu.Lock()
			callNum++
			n := callNum
			mu.Unlock()
			res, err := inner.Run(runCtx, req)
			if n == 1 {
				nr, ok := runstate.IsNotRunnable(err)
				if !ok || nr.Status != wire.WorkflowRunStatusPaused {
					t.Errorf("first round err = %v, want paused NotRunnableError", err)
				}
				// Resume while the first goroutine STILL holds its activeTopologyRuns mark,
				// so EnsurePhaseWork's StartOrchestratedTopologyForRun marks restart and
				// the leaving round takes it up under the same lock.
				if _, resumeErr := wfMgr.Controls.Resume(runCtx, req.Input["workflow_run_id"].(string)); resumeErr != nil {
					t.Errorf("Resume between pause error and mark release: %v", resumeErr)
				}
				close(resumedCh)
			}
			return res, err
		},
	}

	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, run)

	select {
	case <-resumedCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for resume between pause error and mark release")
	}

	testutil.WaitFor(t, "pipeline restarts after mark release and advances to expand", func() bool {
		cur, getErr := wfMgr.Store.Runs.Get(ctx, run.ID)
		return getErr == nil && cur != nil && cur.CurrentPhase == "expand"
	})

	mu.Lock()
	rounds := callNum
	mu.Unlock()
	if rounds != 2 {
		t.Fatalf("orchestrator rounds = %d, want 2 (restart mark should take up resume)", rounds)
	}
	assertEachStageDispatchedOnce(t, rec.dispatched(), []string{"hunt_correctness", "hunt_edges", "hunt_races", "triage"})
}

func TestPauseWhileFirstWorkerIsRunningThenResumeStartsEachWorkerOnce(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess
	rec := f.rec

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	firstRunExited := make(chan error, 1)
	var (
		firstWorkerOnce sync.Once
		firstExitOnce   sync.Once
	)
	origDispatch := rec.dispatchAndSettle
	rec.dispatchAndSettle = func(dCtx context.Context, batchID, unitID string, result wire.WorkerResult) (*orchestration.TopologyUnit, error) {
		isFirst := false
		firstWorkerOnce.Do(func() { isFirst = true })
		if isFirst {
			if _, err := rec.TopologyWorkers.DispatchUnit(dCtx, batchID, unitID); err != nil {
				return nil, err
			}
			claimed, err := f.queue.ClaimNext(dCtx, worker.ClaimRequest{
				ProjectID:       f.project.ID,
				ClaimedBy:       "pause-test-worker",
				ExecutionTarget: wire.ExecutionTargetLocal,
			})
			if err != nil || claimed == nil {
				return nil, errors.New("claim first worker failed")
			}
			// The first worker is now running in worker_jobs. Hold it open until
			// Pause commits, then complete it using the test context (independent
			// of waveCtx cancellation, like a real worker process).
			close(firstStarted)
			select {
			case <-releaseFirst:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if settled, err := f.queue.Complete(ctx, claimed, result); err != nil || !settled {
				return nil, errors.New("complete first worker after pause failed")
			}
			return rec.TopologyWorkers.GetUnit(ctx, batchID, unitID)
		}
		return origDispatch(dCtx, batchID, unitID, result)
	}

	inner := f.handler.Topology.Orchestrator
	f.handler.Topology.Orchestrator = runFuncOrchestrator{
		Orchestrator: inner,
		run: func(runCtx context.Context, req orchestration.RunRequest) (*orchestration.RunResult, error) {
			res, err := inner.Run(runCtx, req)
			firstExitOnce.Do(func() { firstRunExited <- err })
			return res, err
		},
	}
	wfMgr.Children.EnsurePhaseWork = func(resumeCtx context.Context, resumed *wire.WorkflowRun, _ workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if err := f.handler.Topology.StartOrchestratedTopologyForRun(resumeCtx, resumed.SessionID, resumed); err != nil {
			return workflow.WakeOutcomeError, err
		}
		return workflow.WakeOutcomeHeld, nil
	}

	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, run)

	select {
	case <-firstStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for first worker to start")
	}

	_, err = wfMgr.Controls.Pause(ctx, run.ID, "pause while first worker is running")
	testutil.FailErr(t, "Pause while first worker is running", err)
	close(releaseFirst)

	select {
	case firstErr := <-firstRunExited:
		nr, ok := runstate.IsNotRunnable(firstErr)
		if !ok || nr.Status != wire.WorkflowRunStatusPaused {
			t.Fatalf("first topology round err = %v, want paused NotRunnableError", firstErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for paused topology round to exit")
	}

	pausedRun, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get paused run", err)
	if pausedRun.Status != wire.WorkflowRunStatusPaused {
		t.Fatalf("run status after pause = %q, want %q", pausedRun.Status, wire.WorkflowRunStatusPaused)
	}

	resumed, err := wfMgr.Controls.Resume(ctx, run.ID)
	testutil.FailErr(t, "Resume paused run", err)
	if resumed.Status != wire.WorkflowRunStatusRunning {
		t.Fatalf("resumed status = %q, want running", resumed.Status)
	}

	testutil.WaitFor(t, "workflow completes after resume from in-flight worker pause", func() bool {
		cur, getErr := wfMgr.Store.Runs.Get(ctx, run.ID)
		return getErr == nil && cur != nil && cur.CurrentPhase == "expand"
	})

	assertEachStageDispatchedOnce(t, rec.dispatched(), []string{"hunt_correctness", "hunt_edges", "hunt_races", "triage"})
}

func assertEachStageDispatchedOnce(t *testing.T, dispatched, want []string) {
	t.Helper()
	counts := make(map[string]int, len(want))
	for _, stage := range dispatched {
		counts[stage]++
	}
	if len(dispatched) != len(want) {
		t.Fatalf("dispatched stages = %d (%v), want %d (%v)", len(dispatched), dispatched, len(want), want)
	}
	for _, stage := range want {
		if counts[stage] != 1 {
			t.Fatalf("stage %q dispatched %d times (%v), want 1", stage, counts[stage], dispatched)
		}
	}
}

func TestEngineRestartWhilePausedThenResumeContinuesPipeline(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess
	rec := f.rec

	firstRunExited := make(chan struct{})
	var (
		pauseOnce     sync.Once
		firstExitOnce sync.Once
	)
	inner := f.handler.Topology.Orchestrator
	f.handler.Topology.Orchestrator = runFuncOrchestrator{
		Orchestrator: inner,
		run: func(runCtx context.Context, req orchestration.RunRequest) (*orchestration.RunResult, error) {
			res, err := inner.Run(runCtx, req)
			firstExitOnce.Do(func() { close(firstRunExited) })
			return res, err
		},
	}

	wfMgr.Phases.PhaseEnterHook = func(enterCtx context.Context, rc *workflowphases.RunContext, phase workflowdef.PhaseDef) error {
		if rc == nil || phase.ID != "triage" {
			return nil
		}
		pauseOnce.Do(func() {
			if _, err := wfMgr.Controls.Pause(enterCtx, rc.RunID, "pause before restart"); err != nil {
				t.Errorf("Pause run: %v", err)
			}
		})
		return nil
	}

	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, run)

	select {
	case <-firstRunExited:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for paused pipeline to exit before restart")
	}

	// Simulate engine restart: boot recovery runs while paused and must leave the run paused.
	wfMgr.Children.EnsurePhaseWork = func(resumeCtx context.Context, resumed *wire.WorkflowRun, _ workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if err := f.handler.Topology.StartOrchestratedTopologyForRun(resumeCtx, resumed.SessionID, resumed); err != nil {
			return workflow.WakeOutcomeError, err
		}
		return workflow.WakeOutcomeHeld, nil
	}
	testutil.FailErr(t, "RecoverOpenRuns while paused", wfMgr.Children.RecoverOpenRuns(ctx))
	pausedRun, err := wfMgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get paused run after boot recovery", err)
	if pausedRun.Status != wire.WorkflowRunStatusPaused {
		t.Fatalf("status after restart while paused = %q, want paused", pausedRun.Status)
	}
	if got := rec.dispatched(); len(got) != 3 {
		t.Fatalf("dispatched stages after restart while paused = %d (%v), want 3", len(got), got)
	}

	// Now wire EnsurePhaseWork on the restarted runtime and resume.
	wfMgr.Children.EnsurePhaseWork = func(resumeCtx context.Context, resumed *wire.WorkflowRun, _ workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if err := f.handler.Topology.StartOrchestratedTopologyForRun(resumeCtx, resumed.SessionID, resumed); err != nil {
			return workflow.WakeOutcomeError, err
		}
		return workflow.WakeOutcomeHeld, nil
	}
	resumed, err := wfMgr.Controls.Resume(ctx, run.ID)
	testutil.FailErr(t, "Resume after restart", err)
	if resumed.Status != wire.WorkflowRunStatusRunning {
		t.Fatalf("status after resume = %q, want running", resumed.Status)
	}

	testutil.WaitFor(t, "triage completes after restart and resume", func() bool {
		cur, getErr := wfMgr.Store.Runs.Get(ctx, run.ID)
		return getErr == nil && cur != nil && cur.CurrentPhase == "expand"
	})

	if got := rec.dispatched(); len(got) != 4 {
		t.Fatalf("dispatched stages after restart and resume = %d (%v), want 4", len(got), got)
	}
}

func TestRealStepFailureStillFailsWorkflowRun(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "")
	ctx := t.Context()
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess
	rec := f.rec

	rec.dispatchAndSettle = func(context.Context, string, string, wire.WorkerResult) (*orchestration.TopologyUnit, error) {
		return nil, errors.New("synthetic real worker dispatch failure")
	}

	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	f.handler.Topology.StartOrchestratedTopologyForRun(ctx, sess.ID, run)

	testutil.WaitFor(t, "real step failure marks workflow run failed", func() bool {
		cur, getErr := wfMgr.Store.Runs.Get(ctx, run.ID)
		return getErr == nil && cur != nil && cur.Status == wire.WorkflowRunStatusFailed
	})
}
