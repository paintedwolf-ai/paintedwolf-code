package lifecycle_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflow "github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowlifecycle "github.com/lycaon/lycaon/internal/workflow/lifecycle"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestResumeReconcilesTopologyCompletedWhilePaused(t *testing.T) {
	for _, tc := range []struct {
		workflow string
		version  string
		stages   []string
		next     string
	}{
		{"options", "1.0.1", []string{"fan_out"}, "judge"},
		{"bugbash", "1.1.1", []string{"hunt_correctness", "hunt_edges", "hunt_races"}, "triage"},
	} {
		for _, restart := range []bool{false, true} {
			name := tc.workflow + "/same_process"
			if restart {
				name = tc.workflow + "/new_manager"
			}
			t.Run(name, func(t *testing.T) {
				mgr, repositories, _, _ := testManagerWithRegistry(t)
				ctx := t.Context()
				run, err := mgr.Starts.StartHuman(ctx, "sess-1", api.StartWorkflowRunRequest{
					WorkflowID: tc.workflow, WorkflowVersion: tc.version, Request: "Inspect the fixture.",
				})
				testutil.FailErr(t, "start run", err)
				phase := run.CurrentPhase
				_, err = mgr.Controls.Pause(ctx, run.ID, "review")
				testutil.FailErr(t, "pause run", err)
				for _, stage := range tc.stages {
					testutil.FailErr(t, "complete paused stage", mgr.Phases.RecordTopologyStages(ctx, run.ID, map[string]string{stage: "observed result"}, seedStageWorkers(t, mgr, run.ID, stage), ""))
					_, err = mgr.Phases.TryAutoAdvance(ctx, run.ID)
					testutil.FailErr(t, "try auto advance paused stage", err)
				}
				paused, err := mgr.Store.Runs.Get(ctx, run.ID)
				testutil.FailErr(t, "read paused run", err)
				if paused.Status != api.WorkflowRunStatusPaused || paused.CurrentPhase != phase {
					t.Fatalf("paused run moved: %+v", paused)
				}
				if restart {
					fresh := workflow.NewManager(mgr.Store, repositories, mgr.Resolver.Overlay, nil)
					fresh.SetConditionRegistry(mgr.Phases.Registry)
					fresh.Blueprints.Getter = mgr.Blueprints.Getter
					fresh.Presentation.BlueprintGetter = mgr.Blueprints.Getter
					fresh.Approvals.Getter = mgr.Approvals.Getter
					fresh.Blueprints.Creator = mgr.Blueprints.Creator
					fresh.Blueprints.Scaffold.Store = mgr.Blueprints.Scaffold.Store
					mgr = fresh
				}
				wakes, resumedWakes := 0, 0
				mgr.Children.EnsurePhaseWork = func(wakeCtx context.Context, active *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
					if req.NudgeCoordinator {
						vars, err := mgr.Store.Runs.GetScaffoldVars(wakeCtx, active.ID)
						if err != nil {
							return workflow.WakeOutcomeError, err
						}
						if runstate.PhaseWakeFromVars(vars, active).Kind == runstate.PhaseWakeEntry {
							wakes++
						} else {
							resumedWakes++
						}
						return workflow.WakeOutcomeWoken, nil
					}
					return workflow.WakeOutcomeHeld, nil
				}
				commandCtx := runstate.WithExpectedRevision(ctx, paused.Revision)
				resumed, err := mgr.Controls.Resume(commandCtx, run.ID)
				testutil.FailErr(t, "resume completed phase", err)
				if resumed.CurrentPhase != tc.next || resumed.Status != api.WorkflowRunStatusRunning {
					t.Fatalf("resumed phase=%s status=%s, want %s running", resumed.CurrentPhase, resumed.Status, tc.next)
				}
				if wakes != 1 || resumedWakes != 0 {
					t.Fatalf("phase wakes=%d resume wakes=%d, want one phase wake", wakes, resumedWakes)
				}
				_, err = mgr.Controls.Resume(commandCtx, run.ID)
				testutil.FailErr(t, "replay resume", err)
				if wakes != 1 || resumedWakes != 0 {
					t.Fatal("resume replay repeated work")
				}
			})
		}
	}
}

func TestResumeRetainsUnfinishedPhaseWithoutReenteringIt(t *testing.T) {
	mgr, _, _, _ := testManagerWithRegistry(t)
	ctx := t.Context()
	run, err := mgr.Starts.StartHuman(ctx, "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "options", WorkflowVersion: "1.0.1", Request: "Inspect the fixture.",
	})
	testutil.FailErr(t, "start run", err)
	paused, err := mgr.Controls.Pause(ctx, run.ID, "review")
	testutil.FailErr(t, "pause run", err)
	entries, wakes := 0, 0
	mgr.Phases.PhaseEnterHook = func(context.Context, *workflowphases.RunContext, workflowdef.PhaseDef) error {
		entries++
		return nil
	}
	mgr.Children.EnsurePhaseWork = func(ctx context.Context, resumed *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if req.NudgeCoordinator {
			wakes++
		}
		held, holdErr := mgr.Obligations.HostObligationHeld(ctx, resumed.SessionID)
		testutil.FailErr(t, "read resumed host hold", holdErr)
		if !held {
			t.Fatal("unfinished topology lost its hold")
		}
		if req.NudgeCoordinator {
			return workflow.WakeOutcomeWoken, nil
		}
		return workflow.WakeOutcomeHeld, nil
	}
	commandCtx := runstate.WithExpectedRevision(ctx, paused.Revision)
	resumed, err := mgr.Controls.Resume(commandCtx, run.ID)
	testutil.FailErr(t, "resume unfinished phase", err)
	if resumed.CurrentPhase != paused.CurrentPhase || wakes != 1 || entries != 0 {
		t.Fatalf("phase=%s wakes=%d entries=%d", resumed.CurrentPhase, wakes, entries)
	}
	_, err = mgr.Controls.Resume(commandCtx, run.ID)
	testutil.FailErr(t, "replay resume", err)
	if wakes != 1 || entries != 0 {
		t.Fatal("resume replay restarted the phase")
	}
}

type cancelOnPublishSession struct {
	workflowlifecycle.Publication
	cancel func()
}

func (c *cancelOnPublishSession) PublishSession(ctx context.Context, run *api.WorkflowRun) {
	c.cancel()
	c.Publication.PublishSession(ctx, run)
}

type failOnceVarsReader struct {
	runstate.RunsRepository
	failed bool
	err    error
}

func (f *failOnceVarsReader) GetScaffoldVars(ctx context.Context, workflowRunID string) (map[string]any, error) {
	if !f.failed {
		f.failed = true
		return nil, f.err
	}
	return f.RunsRepository.GetScaffoldVars(ctx, workflowRunID)
}

func TestResumeFinishesWithHostContextWhenRequestCanceledAfterCommit(t *testing.T) {
	mgr, _, _, _ := testManagerWithRegistry(t)
	ctx := t.Context()
	run, err := mgr.Starts.StartHuman(ctx, "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "options", WorkflowVersion: "1.0.1", Request: "Inspect the fixture.",
	})
	testutil.FailErr(t, "start run", err)
	paused, err := mgr.Controls.Pause(ctx, run.ID, "review")
	testutil.FailErr(t, "pause run", err)

	reqCtx, cancelReq := context.WithCancel(runstate.WithExpectedRevision(ctx, paused.Revision))
	defer cancelReq()
	mgr.Controls.Publication = &cancelOnPublishSession{
		Publication: mgr.Controls.Publication,
		cancel:      cancelReq,
	}

	wakes := 0
	var wakeCtxErr error
	mgr.Children.EnsurePhaseWork = func(resumeCtx context.Context, _ *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if req.NudgeCoordinator {
			wakes++
			wakeCtxErr = resumeCtx.Err()
			return workflow.WakeOutcomeWoken, nil
		}
		return workflow.WakeOutcomeHeld, nil
	}

	resumed, err := mgr.Controls.Resume(reqCtx, run.ID)
	testutil.FailErr(t, "resume when request canceled after commit", err)
	if reqCtx.Err() == nil {
		t.Fatal("expected request context to be canceled right after commit")
	}
	if resumed.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("resumed status = %q, want running", resumed.Status)
	}
	if wakes != 1 {
		t.Fatalf("EnsurePhaseWork wakes = %d, want 1", wakes)
	}
	if wakeCtxErr != nil {
		t.Fatalf("EnsurePhaseWork received canceled context: %v", wakeCtxErr)
	}
}

func TestResumeRecoversAfterPostCommitReadFailureWithoutDoubleNudge(t *testing.T) {
	for _, tc := range []struct {
		name   string
		replay bool
	}{
		{"replay_same_revision", true},
		{"already_running", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, _, _, _ := testManagerWithRegistry(t)
			ctx := t.Context()
			run, err := mgr.Starts.StartHuman(ctx, "sess-1", api.StartWorkflowRunRequest{
				WorkflowID: "options", WorkflowVersion: "1.0.1", Request: "Inspect the fixture.",
			})
			testutil.FailErr(t, "start run", err)
			paused, err := mgr.Controls.Pause(ctx, run.ID, "review")
			testutil.FailErr(t, "pause run", err)

			transientErr := errors.New("transient vars read failed")
			mgr.Children.Runs = &failOnceVarsReader{
				RunsRepository: mgr.Children.Runs,
				err:            transientErr,
			}

			wakes := 0
			mgr.Children.EnsurePhaseWork = func(_ context.Context, _ *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
				if req.NudgeCoordinator {
					wakes++
					return workflow.WakeOutcomeWoken, nil
				}
				return workflow.WakeOutcomeHeld, nil
			}

			commandCtx := runstate.WithExpectedRevision(ctx, paused.Revision)
			if _, err := mgr.Controls.Resume(commandCtx, run.ID); !errors.Is(err, transientErr) {
				t.Fatalf("first Resume err = %v, want %v", err, transientErr)
			}
			if wakes != 0 {
				t.Fatalf("wakes after failed post-commit read = %d, want 0", wakes)
			}
			afterCommit, err := mgr.Store.Runs.Get(ctx, run.ID)
			testutil.FailErr(t, "reload committed run", err)
			if afterCommit.Status != api.WorkflowRunStatusRunning {
				t.Fatalf("committed run status = %q, want running", afterCommit.Status)
			}

			retryCtx := ctx
			if tc.replay {
				retryCtx = commandCtx
			}
			recovered, err := mgr.Controls.Resume(retryCtx, run.ID)
			testutil.FailErr(t, "retry Resume", err)
			if recovered.Status != api.WorkflowRunStatusRunning || recovered.Revision != afterCommit.Revision {
				t.Fatalf("recovered = (%q, rev %d), want (running, rev %d)", recovered.Status, recovered.Revision, afterCommit.Revision)
			}
			if wakes != 1 {
				t.Fatalf("wakes after recovery Resume = %d, want 1", wakes)
			}

			// Asking Resume again must not transition or nudge the coordinator a second time.
			again, err := mgr.Controls.Resume(retryCtx, run.ID)
			testutil.FailErr(t, "third Resume", err)
			if again.Revision != afterCommit.Revision {
				t.Fatalf("third Resume revision = %d, want %d", again.Revision, afterCommit.Revision)
			}
			if wakes != 1 {
				t.Fatalf("wakes after third Resume = %d, want 1 (no double nudge)", wakes)
			}
		})
	}
}
