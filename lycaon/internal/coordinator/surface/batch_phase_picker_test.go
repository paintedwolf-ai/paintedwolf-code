package surface_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSelectSurfaceBatchPhasePreDispatchAllowsInvestigate(t *testing.T) {
	profile := resolvePickerTurnProfile(
		api.CoordinatorRunContext{WorkflowID: "implement", CurrentPhase: "work"},
		&api.Session{Posture: api.SessionPostureBuild},
		nil,
		"fix the auth bug",
		surface.ImplementSessionState{BatchPhase: "pre_dispatch"},
	)
	if profile.SurfaceID != toolcontract.SurfaceImplementInvestigate {
		t.Fatalf("surface = %q want investigate in pre_dispatch", profile.SurfaceID)
	}
}

func TestSelectSurfaceBatchPhaseDispatchBlocksInvestigateOnHostTurn(t *testing.T) {
	profile := resolvePickerTurnProfile(
		api.CoordinatorRunContext{WorkflowID: "implement", CurrentPhase: "work"},
		&api.Session{Posture: api.SessionPostureBuild},
		nil,
		surface.HostLoopWakeSentinel,
		surface.ImplementSessionState{BatchPhase: "dispatch"},
	)
	if profile.SurfaceID != toolcontract.SurfaceImplementInvestigate {
		t.Fatalf("surface = %q want investigate on host turn without batch readiness", profile.SurfaceID)
	}
}

func TestSelectSurfaceVisibleUserTurnReopensInvestigateDuringBatchResidue(t *testing.T) {
	profile := resolvePickerTurnProfile(
		api.CoordinatorRunContext{WorkflowID: "implement", CurrentPhase: "work"},
		&api.Session{Posture: api.SessionPostureBuild},
		nil,
		"fix the auth bug",
		surface.ImplementSessionState{BatchPhase: "dispatch"},
	)
	if profile.SurfaceID != toolcontract.SurfaceImplementInvestigate {
		t.Fatalf("visible user turn surface = %q want investigate despite dispatch residue", profile.SurfaceID)
	}
}

func TestSelectSurfaceBatchPhaseSynthesizeUsesOrchestrate(t *testing.T) {
	history := completeImplementerHistoryForPicker()
	state := batchReadySessionState()
	state.BatchPhase = "synthesize"
	profile := resolvePickerTurnProfile(
		api.CoordinatorRunContext{WorkflowID: "implement", CurrentPhase: "work"},
		&api.Session{Posture: api.SessionPostureBuild},
		history,
		surface.HostLoopWakeSentinel,
		state,
	)
	if profile.SurfaceID != "implement_synthesis" {
		t.Fatalf("surface = %q want implement_synthesis", profile.SurfaceID)
	}
}

func TestSelectSurfaceBatchPhaseIntegrateUsesOverlayPromote(t *testing.T) {
	profile := resolvePickerTurnProfile(
		api.CoordinatorRunContext{WorkflowID: "implement", CurrentPhase: "work"},
		&api.Session{Posture: api.SessionPostureBuild},
		nil,
		surface.HostLoopWakeSentinel,
		surface.ImplementSessionState{
			BatchPhase:        "integrate",
			PendingOverlayIDs: []string{"job-1"},
		},
	)
	if profile.SurfaceID != surface.SurfaceImplementOverlayPromote {
		t.Fatalf("surface = %q want %q", profile.SurfaceID, surface.SurfaceImplementOverlayPromote)
	}
}

func TestSelectSurfaceBatchPhaseClosedBlocksInvestigateOnLoopWake(t *testing.T) {
	profile := resolvePickerTurnProfile(
		api.CoordinatorRunContext{WorkflowID: "implement", CurrentPhase: "work"},
		&api.Session{Posture: api.SessionPostureBuild},
		nil,
		surface.HostLoopWakeSentinel,
		surface.ImplementSessionState{BatchPhase: "closed"},
	)
	if profile.SurfaceID != toolcontract.SurfaceImplementInvestigate {
		t.Fatalf("closed batch loop wake surface = %q want investigate without batch readiness", profile.SurfaceID)
	}
}
