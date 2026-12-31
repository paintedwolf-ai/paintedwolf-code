package app

import (
	"testing"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

// A phase that names no policy of its own follows its workflow's.
func TestWorkflowPhasesReportTheEffectiveAdvance(t *testing.T) {
	var manifest workflowdef.Manifest
	manifest.Controls.PhaseAdvance = workflowdef.PhaseAdvanceHost
	manifest.PhaseDefs = []workflowdef.PhaseDef{{ID: "default"}, {ID: "own", AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator}}
	phases := projectManifestPhases(&api.WorkflowRun{ID: "run"}, manifest)
	if len(phases) != 2 {
		t.Fatalf("projectManifestPhases count = %d, want 2: %+v", len(phases), phases)
	}
	seen := make(map[string]bool, len(phases))
	for _, phase := range phases {
		seen[phase.PhaseID] = phase.AdvancesAutomatically
	}
	if auto, ok := seen["default"]; !ok || !auto {
		t.Errorf("phase default = (auto=%v, ok=%v), want (true, true)", auto, ok)
	}
	if auto, ok := seen["own"]; !ok || auto {
		t.Errorf("phase own = (auto=%v, ok=%v), want (false, true)", auto, ok)
	}
}
