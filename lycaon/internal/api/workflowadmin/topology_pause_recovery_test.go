package workflowadmin_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestPauseBetweenPipelineStepsPreservesPauseAndResumesOnce(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess
	rec := f.rec

	paused := make(chan struct{})
	var pauseOnce sync.Once

	wfMgr.Phases.PhaseEnterHook = func(enterCtx context.Context, rc *workflowphases.RunContext, phase workflowdef.PhaseDef) error {
		if rc == nil || phase.ID != "triage" {
			return nil
		}
		pauseOnce.Do(func() {
			if _, err := wfMgr.Controls.Pause(enterCtx, rc.RunID, "pause before triage"); err != nil {
				t.Errorf("Pause run before triage: %v", err)
			}
			close(paused)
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
	case <-paused:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the pipeline to pause")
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
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess
	rec := f.rec

	// Hold hunt's advance so triage waits in waitForWorkflowStagePhase while hunt is still current.
	waiting := make(chan struct{})
	var waitOnce sync.Once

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
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess
	rec := f.rec

	before, stop := context.WithCancel(ctx)
	defer stop()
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
			stop()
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
			if n == 1 {
				_, err := inner.Run(before, req)
				if !errors.Is(err, context.Canceled) {
					return nil, err
				}
				// Model an interrupted runner handing back a paused run. Resume
				// under its active mark so only a remembered start can finish.
				if _, resumeErr := wfMgr.Controls.Resume(runCtx, req.Input["workflow_run_id"].(string)); resumeErr != nil {
					t.Errorf("Resume between pause error and mark release: %v", resumeErr)
				}
				close(resumedCh)
				return nil, &runstate.NotRunnableError{RunID: req.Input["workflow_run_id"].(string), Status: wire.WorkflowRunStatusPaused}
			}
			return inner.Run(runCtx, req)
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

	if got := rec.dispatched(); len(got) != 4 {
		t.Fatalf("dispatched stages = %d (%v), want 4", len(got), got)
	}
}

func TestEngineRestartWhilePausedThenResumeContinuesPipeline(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	wfMgr := f.handler.RunControl.Workflows
	sess := f.sess
	rec := f.rec

	before, stop := context.WithCancel(ctx)
	defer stop()
	var pauseOnce sync.Once

	wfMgr.Phases.PhaseEnterHook = func(enterCtx context.Context, rc *workflowphases.RunContext, phase workflowdef.PhaseDef) error {
		if rc == nil || phase.ID != "triage" {
			return nil
		}
		pauseOnce.Do(func() {
			if _, err := wfMgr.Controls.Pause(enterCtx, rc.RunID, "pause before restart"); err != nil {
				t.Errorf("Pause run: %v", err)
			}
			stop()
		})
		return nil
	}

	run, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
	})
	testutil.FailErr(t, "StartHuman bugbash", err)

	_, err = f.handler.Topology.Orchestrator.Run(before, orchestration.RunRequest{
		SessionID: sess.ID, WorkflowID: run.WorkflowID, WorkflowVersion: run.WorkflowVersion,
		Input: map[string]any{
			"project_id": sess.ProjectID, "project_dir": sess.WorkspacePath,
			"workflow_run_id": run.ID, "workflow_id": run.WorkflowID, "workflow_version": run.WorkflowVersion,
			"blueprint_path": run.BlueprintPath,
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("pipeline at shutdown: %v", err)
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
