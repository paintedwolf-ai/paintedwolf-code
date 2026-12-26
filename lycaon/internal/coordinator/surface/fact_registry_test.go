package surface

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestSurfaceFactsAsMap_matchesRegistryKeys(t *testing.T) {
	m := SurfaceFacts{
		HasComposeDraft:                  true,
		ManifestBoundSurface:             toolcontract.SurfaceImplementInvestigate,
		OverlayPromotePending:            3,
		ChildSubroutineBlocksInvestigate: false,
		WorkflowDeclaredMode:             surfacecatalog.ExecutionModeInvestigate,
		InvestigateDefaultEligible:       true,
		InvestigateHardBlock:             false,
		WorkersInFlight:                  1,
		HostCycleTurn:                    true,
		OpenRepairSinceUserIntent:        false,
		BatchReadyForSynthesis:           true,
		Posture:                          "build",
	}.AsMap()
	for _, name := range registeredSurfaceFactNames {
		if _, ok := m[name]; !ok {
			t.Fatalf("AsMap missing registered fact %q", name)
		}
	}
	if len(m) != len(registeredSurfaceFactNames) {
		t.Fatalf("AsMap len = %d want %d", len(m), len(registeredSurfaceFactNames))
	}
}

func TestSurfaceFactsRegistry_structFieldClosure(t *testing.T) {
	fieldToFact := map[string]string{
		"HasComposeDraft":                       FactHasComposeDraft,
		"ManifestBoundSurface":                  FactManifestBoundSurface,
		"OverlayPromotePending":                 FactOverlayPromotePending,
		"ChildSubroutineBlocksInvestigate":      FactChildSubroutineBlocksInvestigate,
		"WorkflowDeclaredMode":                  FactWorkflowDeclaredMode,
		"InvestigateDefaultEligible":            FactInvestigateDefaultEligible,
		"InvestigateHardBlock":                  FactInvestigateHardBlock,
		"WorkersInFlight":                       FactWorkersInFlight,
		"WorkersDelivered":                      FactWorkersDelivered,
		"HostCycleTurn":                         FactHostCycleTurn,
		"WorkerTaskFinishedTurn":                FactWorkerTaskFinishedTurn,
		"HostLoopWakeTurn":                      FactHostLoopWakeTurn,
		"OpenRepairSinceUserIntent":             FactOpenRepairSinceUserIntent,
		"BatchReadyForSynthesis":                FactBatchReadyForSynthesis,
		"WrapupGatesLoaded":                     FactWrapupGatesLoaded,
		"VerifyUnverified":                      FactVerifyUnverified,
		"VisibleUserTurn":                       FactVisibleUserTurn,
		"Posture":                               FactPosture,
		"Mode":                                  FactMode,
		"ProgressHasOpenSteps":                  FactProgressHasOpenSteps,
		"ProgressMissing":                       FactProgressMissing,
		"ProgressGatedToolAttemptedSinceIntent": FactProgressGatedToolAttemptedSinceIntent,
		"PhaseHostHeld":                         FactPhaseHostHeld,
	}
	if len(fieldToFact) != len(registeredSurfaceFactNames) {
		t.Fatalf("field map len = %d registered = %d", len(fieldToFact), len(registeredSurfaceFactNames))
	}
	seen := make(map[string]struct{}, len(fieldToFact))
	for field, fact := range fieldToFact {
		if !IsKnownFact(fact) {
			t.Fatalf("field %s maps to unknown fact %q", field, fact)
		}
		seen[fact] = struct{}{}
	}
	for _, name := range registeredSurfaceFactNames {
		if _, ok := seen[name]; !ok {
			t.Fatalf("registered fact %q has no SurfaceFacts field", name)
		}
	}
}

func TestIsKnownFact_closure(t *testing.T) {
	for _, name := range registeredSurfaceFactNames {
		if !IsKnownFact(name) {
			t.Fatalf("IsKnownFact(%q) = false", name)
		}
	}
	for _, unknown := range []string{"", "not_a_fact", "batch_phase"} {
		if IsKnownFact(unknown) {
			t.Fatalf("IsKnownFact(%q) should be false", unknown)
		}
	}
	if len(factKinds) != len(registeredSurfaceFactNames) {
		t.Fatalf("factKinds len = %d registered = %d", len(factKinds), len(registeredSurfaceFactNames))
	}
}

var registeredSurfaceFactNames = []string{
	FactHasComposeDraft,
	FactManifestBoundSurface,
	FactOverlayPromotePending,
	FactChildSubroutineBlocksInvestigate,
	FactWorkflowDeclaredMode,
	FactInvestigateDefaultEligible,
	FactInvestigateHardBlock,
	FactWorkersInFlight,
	FactWorkersDelivered,
	FactHostCycleTurn,
	FactWorkerTaskFinishedTurn,
	FactHostLoopWakeTurn,
	FactOpenRepairSinceUserIntent,
	FactBatchReadyForSynthesis,
	FactWrapupGatesLoaded,
	FactVerifyUnverified,
	FactVisibleUserTurn,
	FactPosture,
	FactMode,
	FactProgressHasOpenSteps,
	FactProgressMissing,
	FactProgressGatedToolAttemptedSinceIntent,
	FactPhaseHostHeld,
}
