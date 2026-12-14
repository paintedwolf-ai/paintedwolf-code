package assembly

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
)

func TestWorkerLegProjectionKeepsDispatchFactsIndependent(t *testing.T) {
	for _, leg := range []inject.WorkerLegContext{
		{AgentType: "implementer", RequiresIsolation: true},
		{TopologyPattern: "fanout", WorkflowID: "investigate", PhaseID: "review"},
		{AgentType: "reviewer", TopologyPattern: "pipeline", PhaseID: "review"},
	} {
		got := inject.BuildWorkerLegInjectData(leg)
		if got.AgentType != leg.AgentType || got.Topology != leg.TopologyPattern ||
			got.WorkflowID != leg.WorkflowID || got.Phase != leg.PhaseID || got.RequiresIsolation != leg.RequiresIsolation {
			t.Errorf("dispatch facts changed from %+v to %+v", leg, got)
		}
	}
}

func TestFilterChecklistDedup(t *testing.T) {
	checklist := []string{"Read the plan", "Run tests"}
	process := []string{"Read the plan"}
	got := FilterChecklistDedup(checklist, process)
	if len(got) != 1 || got[0] != "Run tests" {
		t.Fatalf("checklist = %v", got)
	}
}
