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
	for _, phase := range projectManifestPhases(&api.WorkflowRun{ID: "run"}, manifest) {
		if want := phase.PhaseID == "default"; phase.AdvancesAutomatically != want {
			t.Errorf("phase %s advances automatically = %v, want %v", phase.PhaseID, phase.AdvancesAutomatically, want)
		}
	}
}
