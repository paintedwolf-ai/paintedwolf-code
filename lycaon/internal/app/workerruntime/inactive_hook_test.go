package workerruntime

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workflows"
	"github.com/lycaon/lycaon/internal/session"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/persistence"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/pkg/api"
)

type failingGetRunsRepo struct {
	runstate.RunsRepository
	err error
}

func (f failingGetRunsRepo) Get(context.Context, string) (*api.WorkflowRun, error) {
	return nil, f.err
}

func TestOnWorkflowPhaseEnterReturnsRunReadError(t *testing.T) {
	db := testdbfixture.Open(t, "phase-enter-err.db")
	store := persistence.New(db)
	readErr := errors.New("workflow run read failed")
	store.Runs = failingGetRunsRepo{RunsRepository: store.Runs, err: readErr}
	sessionHost := session.NewHost(sessionstore.NewSQL(db), session.Models{Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	r := &Runtime{}
	r.SetDependencies(Dependencies{
		Sessions:  &sessions.Runtime{Manager: sessionHost},
		Workflows: &workflows.Runtime{Manager: &workflow.RunManager{Store: store}},
		StartOrchestratedTopology: func(context.Context, string, *api.WorkflowRun) error {
			t.Fatal("StartOrchestratedTopology must not run when Runs.Get fails")
			return nil
		},
	})
	rc := &workflowphases.RunContext{SessionID: "sess-1", RunID: "run-1", Phase: "triage", PreviousPhase: "hunt"}
	def := workflowdef.PhaseDef{ID: "triage", BindTopologyStage: "triage"}
	if err := r.OnWorkflowPhaseEnter(t.Context(), rc, def); !errors.Is(err, readErr) {
		t.Fatalf("OnWorkflowPhaseEnter err = %v, want %v", err, readErr)
	}
}

func TestStaleResumeAndApprovalReportInactiveRun(t *testing.T) {
	db := testdbfixture.Open(t, "inactive.db")
	r := &Runtime{}
	r.SetDependencies(Dependencies{Workflows: &workflows.Runtime{Manager: &workflow.RunManager{Store: persistence.New(db)}}})
	run := &api.WorkflowRun{ID: "retired", SessionID: "idle"}
	var sessions actionoutcome.Sessions
	s := sessions.For(run.SessionID)
	for _, kind := range []api.ContinuationAction{api.ContinuationActionWorkflowResume, api.ContinuationActionPlanApproval} {
		ctx, a := actionoutcome.Capture(t.Context(), kind)
		outcome, err := r.EnsureWorkflowPhaseActive(ctx, run, workflow.PhaseWorkRequest{NudgeCoordinator: true})
		testutil.FailErr(t, "EnsureWorkflowPhaseActive", err)
		if outcome != workflow.WakeOutcomeHeld {
			t.Fatalf("%s: outcome = %v, want WakeOutcomeHeld", kind, outcome)
		}
		a.Commit(s, run.SessionID, nil)
		out, err := s.Actions.Await(ctx, a.ID())
		testutil.FailErr(t, "await inactive hook", err)
		if out.State != api.ContinuationStateNotContinued || out.Reason != api.ContinuationReasonRunInactive {
			t.Fatalf("%s: %+v", kind, out)
		}
	}
}

func TestUnreadableObligationStopsTheWakeAndReportsLookupFailure(t *testing.T) {
	db := testdbfixture.Open(t, "obligation.db")
	store := persistence.New(db)
	r := &Runtime{}
	r.SetDependencies(Dependencies{Workflows: &workflows.Runtime{Manager: &workflow.RunManager{Obligations: &workflow.Obligations{Runs: store.Runs}}}})
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	ctx, a := actionoutcome.Capture(cancelled, api.ContinuationActionWorkflowResume)
	turnCancelled := false
	outcome, err := r.parkWorkflowObligation(ctx, "chat", func() { turnCancelled = true })
	if err == nil || outcome != workflow.WakeOutcomeError {
		t.Fatalf("unreadable obligation = (%v, %v), want (WakeOutcomeError, error)", outcome, err)
	}
	if turnCancelled {
		t.Fatal("unreadable obligation unexpectedly cancelled the preceding turn")
	}
	var sessions actionoutcome.Sessions
	s := sessions.For("chat")
	a.Commit(s, "chat", nil)
	out, err := s.Actions.Await(t.Context(), a.ID())
	testutil.FailErr(t, "await obligation lookup", err)
	if out.State != api.ContinuationStateFailed || out.FailureCode != string(api.HostContinuationFailureHostLookupFailed) || out.TurnID != "" {
		t.Fatalf("obligation lookup outcome = %+v", out)
	}
}

type failingActiveRunsRepo struct {
	runstate.RunsRepository
	err error
}

func (f failingActiveRunsRepo) ActiveBySession(context.Context, string) (*api.WorkflowRun, error) {
	return nil, f.err
}

func TestEnsureWorkflowPhaseActiveHoldsUnreadyRequestAndReturnsReadError(t *testing.T) {
	db := testdbfixture.Open(t, "phase-active-gate.db")
	st := persistence.New(db)
	r := &Runtime{}
	r.SetDependencies(Dependencies{Workflows: &workflows.Runtime{Manager: &workflow.RunManager{Store: st}}})

	outcome, err := r.EnsureWorkflowPhaseActive(t.Context(), nil, workflow.PhaseWorkRequest{NudgeCoordinator: true})
	testutil.FailErr(t, "nil run", err)
	if outcome != workflow.WakeOutcomeHeld {
		t.Fatalf("nil run outcome = %v, want WakeOutcomeHeld", outcome)
	}

	readErr := errors.New("active run read failed")
	failStore := persistence.New(db)
	failStore.Runs = failingActiveRunsRepo{RunsRepository: failStore.Runs, err: readErr}
	rFail := &Runtime{}
	rFail.SetDependencies(Dependencies{Workflows: &workflows.Runtime{Manager: &workflow.RunManager{Store: failStore}}})
	outcome, err = rFail.EnsureWorkflowPhaseActive(t.Context(), &api.WorkflowRun{ID: "r1", SessionID: "s1"}, workflow.PhaseWorkRequest{})
	if outcome != workflow.WakeOutcomeError || !errors.Is(err, readErr) {
		t.Fatalf("active read error = (%v, %v), want (WakeOutcomeError, %v)", outcome, err, readErr)
	}

	reqDef := &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Question: "What?"}
	for _, tc := range []struct {
		name string
		vars map[string]any
	}{
		{name: "awaiting_request", vars: runstate.InitializeRequestVars(nil, reqDef, "", false)},
		{name: "needs_initial_activation", vars: runstate.SetRequestState(nil, reqDef, runstate.RequestStatusResolved, "go", "explicit", 1, false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessID := "sess-" + tc.name
			testdbseed.InsertSession(t, db, sessID, testdbseed.DefaultProjectID)
			run := &api.WorkflowRun{
				SessionID: sessID, WorkflowID: "plan", WorkflowVersion: "1.0.0",
				Status: api.WorkflowRunStatusRunning, CurrentPhase: "work",
			}
			testutil.FailErr(t, "create run", runstatetest.Start(t.Context(), st, run, "", tc.vars))
			outcome, err := r.EnsureWorkflowPhaseActive(t.Context(), run, workflow.PhaseWorkRequest{NudgeCoordinator: true})
			testutil.FailErr(t, "EnsureWorkflowPhaseActive", err)
			if outcome != workflow.WakeOutcomeHeld {
				t.Fatalf("%s outcome = %v, want WakeOutcomeHeld", tc.name, outcome)
			}
		})
	}
}
