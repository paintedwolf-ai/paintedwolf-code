package surface_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestComputeSurfaceFacts_reflectsSources(t *testing.T) {
	history := []api.Message{
		visibleTurnMessage("Survey the repo"),
		{Role: api.MessageRoleAssistant, Content: `<task job_id="j1" status="complete">done</task>`},
		hostLoopTurnMessage(),
	}
	runCtx := api.CoordinatorRunContext{
		HasComposeDraft:              true,
		WorkflowID:                   "plan",
		CurrentPhase:                 "research",
		PhaseCoordinatorSurface:      "plan_research",
		RunStatus:                    string(api.WorkflowRunStatusPausedOnChild),
		WorkflowDefaultExecutionMode: surfacecatalog.ExecutionModeOrchestrate,
	}
	eligible := false
	runCtx.WorkflowInvestigateEligible = &eligible
	sess := &api.Session{
		Posture: api.SessionPostureSpec,
	}
	state := surface.ImplementSessionState{
		WorkersInFlight:           2,
		PendingOverlayIDs:         []string{"j-overlay"},
		WrapupGatesLoaded:         true,
		BatchReadyForSynthesis:    true,
		OpenRepairSinceUserIntent: true,
	}

	facts := surface.ComputeSurfaceFacts(runCtx, sess, history, state)

	if !facts.HasComposeDraft {
		t.Fatal("HasComposeDraft")
	}
	if facts.ManifestBoundSurface != "plan_research" {
		t.Fatalf("ManifestBoundSurface = %q", facts.ManifestBoundSurface)
	}
	if facts.OverlayPromotePending != 1 {
		t.Fatalf("OverlayPromotePending = %d want 1", facts.OverlayPromotePending)
	}
	if !facts.ChildSubroutineBlocksInvestigate {
		t.Fatal("ChildSubroutineBlocksInvestigate")
	}
	if facts.WorkflowDeclaredMode != surfacecatalog.ExecutionModeOrchestrate {
		t.Fatalf("WorkflowDeclaredMode = %q", facts.WorkflowDeclaredMode)
	}
	if facts.InvestigateDefaultEligible {
		t.Fatal("InvestigateDefaultEligible should be false")
	}
	if !facts.InvestigateHardBlock {
		t.Fatal("InvestigateHardBlock expected for paused_on_child + host cycle")
	}
	if facts.WorkersInFlight != 2 {
		t.Fatalf("WorkersInFlight = %d", facts.WorkersInFlight)
	}
	if !facts.HostCycleTurn {
		t.Fatal("HostCycleTurn")
	}
	if !facts.OpenRepairSinceUserIntent {
		t.Fatal("OpenRepairSinceUserIntent")
	}
	if !facts.BatchReadyForSynthesis {
		t.Fatal("BatchReadyForSynthesis")
	}
	if facts.Posture != "spec" {
		t.Fatalf("Posture = %q", facts.Posture)
	}
}

func TestComputeSurfaceFacts_visibleUserClearsHardBlockWhenStructuralGuardsClear(t *testing.T) {
	runCtx := api.CoordinatorRunContext{WorkflowID: "implement", WorkflowInvestigateEligible: new(true), CurrentPhase: "work"}
	sess := &api.Session{Posture: api.SessionPostureBuild}
	facts := surface.ComputeSurfaceFacts(runCtx, sess, []api.Message{visibleTurnMessage("fix the auth bug")}, surface.ImplementSessionState{})
	if facts.InvestigateHardBlock {
		t.Fatal("visible user turn should clear soft investigate blocks")
	}
	if facts.HostCycleTurn {
		t.Fatal("visible user is not a host-cycle turn")
	}
	if !facts.InvestigateDefaultEligible {
		t.Fatal("enriched ambient implement should be investigate-default eligible")
	}
}

func TestComputeSurfaceFacts_investigateDefaultEligibleAmbient(t *testing.T) {
	runCtx := api.CoordinatorRunContext{WorkflowID: "implement", WorkflowInvestigateEligible: new(true), CurrentPhase: "work"}
	facts := surface.ComputeSurfaceFacts(runCtx, &api.Session{}, []api.Message{visibleTurnMessage("hello")}, surface.ImplementSessionState{})
	if !facts.InvestigateDefaultEligible {
		t.Fatal("enriched ambient implement run should be investigate-default eligible")
	}
}
