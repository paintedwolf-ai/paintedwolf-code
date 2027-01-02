package workflowadmin_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type failingTopologySessionStore struct {
	requestscope.Sessions
	err error
}

func (s failingTopologySessionStore) Get(context.Context, string) (*wire.Session, error) {
	return nil, s.err
}

type failingRequestVarsRepo struct {
	runstate.RunsRepository
	err error
}

func (r failingRequestVarsRepo) GetScaffoldVars(context.Context, string) (map[string]any, error) {
	return nil, r.err
}

func TestStartOrchestratedTopologyErrorsAndHoldBehavior(t *testing.T) {
	t.Run("unbound_phase_returns_nil_without_starting", func(t *testing.T) {
		f := newTopologyAdvanceFixture(t, "")
		ctx := t.Context()
		wfMgr := f.handler.RunControl.Workflows
		run, err := wfMgr.Starts.StartHuman(ctx, f.sess.ID, wire.StartWorkflowRunRequest{
			WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
		})
		testutil.FailErr(t, "StartHuman bugbash", err)
		// Phases "hunt" and "triage" are gated on their stages; "expand" has no topology.
		_, err = f.sessions.DB().ExecContext(ctx, "UPDATE workflow_runs SET current_phase = 'expand' WHERE id = ?", run.ID)
		testutil.FailErr(t, "move run to expand", err)
		unbound, err := wfMgr.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "reload unbound run", err)
		if unbound.CurrentPhase != "expand" {
			t.Fatalf("CurrentPhase = %q, want expand", unbound.CurrentPhase)
		}
		testutil.FailErr(t, "unbound phase start", f.handler.Topology.StartOrchestratedTopologyForRun(ctx, f.sess.ID, unbound))
		testutil.FailErr(t, "wait for the started work", f.server.WaitForBackground(ctx))
		if got := f.rec.dispatched(); len(got) != 0 {
			t.Fatalf("dispatched stages for unbound phase = %v, want none", got)
		}
	})

	t.Run("open_request_not_ready_returns_nil_and_does_not_hold", func(t *testing.T) {
		f := newTopologyAdvanceFixture(t, "")
		ctx := t.Context()
		wfMgr := f.handler.RunControl.Workflows
		run, err := wfMgr.Starts.StartHuman(ctx, f.sess.ID, wire.StartWorkflowRunRequest{
			WorkflowID: "options", WorkflowVersion: "1.0.1",
		})
		testutil.FailErr(t, "StartHuman options without request", err)
		wfMgr.Children.EnsurePhaseWork = func(recCtx context.Context, r *wire.WorkflowRun, _ workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
			if err := f.handler.Topology.StartOrchestratedTopologyForRun(recCtx, r.SessionID, r); err != nil {
				return workflow.WakeOutcomeError, err
			}
			return workflow.WakeOutcomeHeld, nil
		}
		testutil.FailErr(t, "RecoverOpenRuns with open request", wfMgr.Children.RecoverOpenRuns(ctx))
		got, err := wfMgr.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "reload run with open request", err)
		if got.Status != wire.WorkflowRunStatusRunning {
			t.Fatalf("status with open request = %q, want running (not held)", got.Status)
		}
		testutil.FailErr(t, "wait for the started work", f.server.WaitForBackground(ctx))
		if dispatched := f.rec.dispatched(); len(dispatched) != 0 {
			t.Fatalf("dispatched stages while request open = %v, want none", dispatched)
		}
	})

	t.Run("unreadable_request_state_returns_error_and_holds_run", func(t *testing.T) {
		f := newTopologyAdvanceFixture(t, "")
		ctx := t.Context()
		wfMgr := f.handler.RunControl.Workflows
		run, err := wfMgr.Starts.StartHuman(ctx, f.sess.ID, wire.StartWorkflowRunRequest{
			WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
		})
		testutil.FailErr(t, "StartHuman bugbash", err)

		readErr := errors.New("request vars unavailable")
		f.handler.Topology.Requests.Runs = failingRequestVarsRepo{
			RunsRepository: f.handler.Topology.Requests.Runs,
			err:            readErr,
		}
		if err := f.handler.Topology.StartOrchestratedTopologyForRun(ctx, f.sess.ID, run); !errors.Is(err, readErr) {
			t.Fatalf("StartOrchestratedTopologyForRun err = %v, want %v", err, readErr)
		}
		wfMgr.Children.EnsurePhaseWork = func(recCtx context.Context, r *wire.WorkflowRun, _ workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
			if err := f.handler.Topology.StartOrchestratedTopologyForRun(recCtx, r.SessionID, r); err != nil {
				return workflow.WakeOutcomeError, err
			}
			return workflow.WakeOutcomeHeld, nil
		}
		testutil.FailErr(t, "RecoverOpenRuns with unreadable request", wfMgr.Children.RecoverOpenRuns(ctx))
		held, err := wfMgr.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "reload held run", err)
		if held.Status != wire.WorkflowRunStatusPaused || held.PauseReason != workflow.PauseReasonRecoveryHeld {
			t.Fatalf("held run = (%q, %q), want (paused, %q)", held.Status, held.PauseReason, workflow.PauseReasonRecoveryHeld)
		}
	})

	t.Run("unreadable_session_returns_error_and_holds_run", func(t *testing.T) {
		f := newTopologyAdvanceFixture(t, "")
		ctx := t.Context()
		wfMgr := f.handler.RunControl.Workflows
		run, err := wfMgr.Starts.StartHuman(ctx, f.sess.ID, wire.StartWorkflowRunRequest{
			WorkflowID: "bugbash", WorkflowVersion: "1.1.1", Request: "check bugs",
		})
		testutil.FailErr(t, "StartHuman bugbash", err)

		sessErr := errors.New("session store unavailable")
		f.handler.Topology.SessionStore = failingTopologySessionStore{
			Sessions: f.handler.Topology.SessionStore,
			err:      sessErr,
		}
		if err := f.handler.Topology.StartOrchestratedTopologyForRun(ctx, f.sess.ID, run); !errors.Is(err, sessErr) {
			t.Fatalf("StartOrchestratedTopologyForRun err = %v, want %v", err, sessErr)
		}
		wfMgr.Children.EnsurePhaseWork = func(recCtx context.Context, r *wire.WorkflowRun, _ workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
			if err := f.handler.Topology.StartOrchestratedTopologyForRun(recCtx, r.SessionID, r); err != nil {
				return workflow.WakeOutcomeError, err
			}
			return workflow.WakeOutcomeHeld, nil
		}
		testutil.FailErr(t, "RecoverOpenRuns with unreadable session", wfMgr.Children.RecoverOpenRuns(ctx))
		held, err := wfMgr.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "reload held run", err)
		if held.Status != wire.WorkflowRunStatusPaused || held.PauseReason != workflow.PauseReasonRecoveryHeld {
			t.Fatalf("held run = (%q, %q), want (paused, %q)", held.Status, held.PauseReason, workflow.PauseReasonRecoveryHeld)
		}
	})
}

func TestStartWorkflowRunHoldsRunOnFailedTopologyLaunch(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "")
	bugbash, err := f.handler.RunControl.Workflows.Resolver.ForSession(t.Context(), f.sess.WorkspacePath, f.sess.ID, "bugbash", "1.1.1")
	testutil.FailErr(t, "load bugbash manifest", err)
	bugbash.Retired = false
	f.handler.RunControl.Workflows.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		workflowdef.ManifestKey(bugbash.ID, bugbash.Version): bugbash,
	})
	f.handler.Topology.SessionStore = failingTopologySessionStore{
		Sessions: f.handler.Topology.SessionStore,
		err:      errors.New("session store unavailable for topology launch"),
	}
	body := fmt.Sprintf(`{"operation_id":%q,"workflow_id":"bugbash","workflow_version":"1.1.1","request":"check bugs"}`, uuid.NewString())
	got := decodeOK[wire.WorkflowRun](t, f.postJSON(t, "/v1/sessions/"+f.sess.ID+"/workflow-runs", body), http.StatusCreated)
	if got.Status != wire.WorkflowRunStatusPaused || got.PauseReason != workflow.PauseReasonRecoveryHeld {
		t.Fatalf("response run = (%q, %q), want (paused, %q)", got.Status, got.PauseReason, workflow.PauseReasonRecoveryHeld)
	}
	stored, err := f.handler.RunControl.Workflows.Store.Runs.Get(t.Context(), got.ID)
	testutil.FailErr(t, "reload started run", err)
	if stored.Status != wire.WorkflowRunStatusPaused || stored.PauseReason != workflow.PauseReasonRecoveryHeld {
		t.Fatalf("stored run = (%q, %q), want (paused, %q)", stored.Status, stored.PauseReason, workflow.PauseReasonRecoveryHeld)
	}
}

func TestLaunchBlueprintHoldsRunOnFailedTopologyLaunch(t *testing.T) {
	f := newTopologyAdvanceFixture(t, "")
	planManifest, err := f.handler.RunControl.Workflows.Resolver.ForSession(t.Context(), f.sess.WorkspacePath, f.sess.ID, "plan", "1.0.1")
	testutil.FailErr(t, "load plan manifest", err)
	bugbash, err := f.handler.RunControl.Workflows.Resolver.ForSession(t.Context(), f.sess.WorkspacePath, f.sess.ID, "bugbash", "1.1.1")
	testutil.FailErr(t, "load bugbash manifest", err)
	bugbash.Retired = false
	bugbash.Blueprint = planManifest.Blueprint
	f.handler.RunControl.Workflows.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{
		workflowdef.ManifestKey(bugbash.ID, bugbash.Version): bugbash,
	})
	f.handler.Topology.SessionStore = failingTopologySessionStore{
		Sessions: f.handler.Topology.SessionStore,
		err:      errors.New("session store unavailable for topology launch"),
	}
	bp, err := f.blueprints.Create(t.Context(), f.project.ID, "Launch plan", "", "", "# Plan\n")
	testutil.FailErr(t, "create blueprint", err)

	launched := decodeOK[wire.LaunchBlueprintResponse](t,
		f.postJSON(t, "/v1/projects/"+f.project.ID+"/blueprints/"+bp.ID+"/launch", `{"target_workflow_id":"bugbash"}`),
		http.StatusCreated)
	if launched.SessionID == "" || launched.WorkflowRunID == "" {
		t.Fatalf("launch response = %+v, want session_id and workflow_run_id", launched)
	}
	stored, err := f.handler.RunControl.Workflows.Store.Runs.Get(t.Context(), launched.WorkflowRunID)
	testutil.FailErr(t, "reload launched run", err)
	if stored.Status != wire.WorkflowRunStatusPaused || stored.PauseReason != workflow.PauseReasonRecoveryHeld {
		t.Fatalf("stored launched run = (%q, %q), want (paused, %q)", stored.Status, stored.PauseReason, workflow.PauseReasonRecoveryHeld)
	}
}
