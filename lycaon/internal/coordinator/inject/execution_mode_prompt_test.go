package inject

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
)

func TestComputeModeTransitionColdStart(t *testing.T) {
	got := surface.ComputeModeTransition("", surfacecatalog.ExecutionModeInvestigate, nil)
	if got.ExecutionModeEntered != "" || got.ExecutionModeLeft != "" {
		t.Fatalf("cold start entered/left should be empty: %+v", got)
	}
	if got.ExecutionMode != surfacecatalog.ExecutionModeInvestigate {
		t.Fatalf("execution_mode = %q", got.ExecutionMode)
	}
}

func TestComputeModeTransitionExplicitWorkflowDefault(t *testing.T) {
	got := surface.ComputeModeTransition("", surfacecatalog.ExecutionModeOrchestrate, []surface.ModeTransitionCause{{
		Kind: surface.ModeTransitionCauseWorkflowDefault,
		Mode: surfacecatalog.ExecutionModeOrchestrate,
	}})
	if got.ExecutionModeEntered != surfacecatalog.ExecutionModeOrchestrate {
		t.Fatalf("entered = %q", got.ExecutionModeEntered)
	}
	if got.ExecutionModeLeft != "" {
		t.Fatalf("explicit entry suppresses left: %+v", got)
	}
}

func TestComputeModeTransitionActionDriven(t *testing.T) {
	got := surface.ComputeModeTransition(surfacecatalog.ExecutionModeInvestigate, surfacecatalog.ExecutionModeOrchestrate, nil)
	if got.ExecutionModeEntered != surfacecatalog.ExecutionModeOrchestrate {
		t.Fatalf("entered = %q", got.ExecutionModeEntered)
	}
	if got.ExecutionModeLeft != surfacecatalog.ExecutionModeInvestigate {
		t.Fatalf("left = %q", got.ExecutionModeLeft)
	}
}

func TestComputeModeTransitionSteady(t *testing.T) {
	got := surface.ComputeModeTransition(surfacecatalog.ExecutionModeOrchestrate, surfacecatalog.ExecutionModeOrchestrate, nil)
	if got.ExecutionModeEntered != "" || got.ExecutionModeLeft != "" {
		t.Fatalf("steady turn should not enter/leave: %+v", got)
	}
}

func TestComputeModeTransitionAtMostOneCause(t *testing.T) {
	causes := []surface.ModeTransitionCause{
		{Kind: surface.ModeTransitionCauseWorkflowDefault, Mode: surfacecatalog.ExecutionModeInvestigate},
		{Kind: surface.ModeTransitionCausePhaseHook, Mode: surfacecatalog.ExecutionModeOrchestrate},
	}
	got := surface.ComputeModeTransition("", surfacecatalog.ExecutionModeInvestigate, causes)
	if got.ExecutionModeEntered != surfacecatalog.ExecutionModeInvestigate {
		t.Fatalf("first cause wins: entered=%q", got.ExecutionModeEntered)
	}
}
