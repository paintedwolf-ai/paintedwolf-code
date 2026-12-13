package assembly

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
)

func TestBuildWorkerPromptContextDefaultTopology(t *testing.T) {
	got := inject.BuildWorkerPromptContext(inject.WorkerLegContext{})
	if got.TopologyPattern != "pipeline" {
		t.Fatalf("topology = %q want pipeline", got.TopologyPattern)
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
