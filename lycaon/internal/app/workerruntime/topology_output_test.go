package workerruntime

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

// Entering a phase carries the output of the stage bound by the phase that
// leads into it, for every shipped manifest phase, and nothing else.
func TestEnteredTopologyOutputFollowsDeclaredBinding(t *testing.T) {
	reg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "workflowdef.RegistryFromDirs failed", err)
	for key, m := range reg.All() {
		vars := map[string]any{}
		for _, def := range m.PhaseDefs {
			if def.BindTopologyStage != "" {
				vars = runstate.MarkTopologyStage(vars, def.BindTopologyStage, "output of "+def.ID)
			}
		}
		for _, entered := range m.PhaseDefs {
			want := ""
			for _, def := range m.PhaseDefs {
				if def.Next == entered.ID && def.BindTopologyStage != "" && want == "" {
					want = "output of " + def.ID
				}
			}
			if got := enteredTopologyOutput(m, entered.ID, vars); got != want {
				t.Fatalf("%s entering %s: output %q want %q", key, entered.ID, got, want)
			}
		}
	}
}

func TestEnteredTopologyOutputClearsOnRevisitWithoutTextAndReadsLegacySavedRun(t *testing.T) {
	m := workflowdef.Manifest{
		ID: "revisit-output", Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", BindTopologyStage: "work", Next: "review"},
			{ID: "review"},
		},
	}

	// Visit 1 records output; phase re-entry clears it; visit 2 finishes without text.
	vars := runstate.MarkTopologyStage(nil, "work", "visit-1 output")
	if got := enteredTopologyOutput(m, "review", vars); got != "visit-1 output" {
		t.Fatalf("visit-1 output = %q, want visit-1 output", got)
	}
	vars = runstate.ClearTopologyStages(vars, []string{"work"})
	vars = runstate.MarkTopologyStage(vars, "work", "")
	if got := enteredTopologyOutput(m, "review", vars); got != "" {
		t.Fatalf("visit-2 without text leaked prior output %q", got)
	}

	// A run saved by 1.0.2 stores output in topology_stages[stage].output alongside topology_outputs.
	legacySaved := map[string]any{
		"topology_stages": map[string]any{
			"work": map[string]any{"complete": true, "output": "saved-by-1.0.2"},
		},
		"topology_outputs": map[string]any{"work": "saved-by-1.0.2"},
	}
	if got := enteredTopologyOutput(m, "review", legacySaved); got != "saved-by-1.0.2" {
		t.Fatalf("legacy 1.0.2 saved output = %q, want saved-by-1.0.2", got)
	}
}

// Every shipped topology maps to its declared pattern; other ids pass through.
func TestTopologyPatternFollowsDeclaredPattern(t *testing.T) {
	catalog, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "extpacks.CatalogForConsumers failed", err)
	seen := 0
	for _, unit := range catalog.LoadedUnitIDs() {
		id, ok := strings.CutPrefix(unit, "workflows/_topologies/")
		if !ok {
			continue
		}
		seen++
		spec, err := orchestration.TopologySpecForID(catalog, id)
		testutil.FailErr(t, "orchestration.TopologySpecForID failed", err)
		if got := topologyPattern(catalog, id); got != string(spec.Pattern) {
			t.Fatalf("%s: pattern %q want %q", id, got, spec.Pattern)
		}
	}
	if seen == 0 {
		t.Fatal("no shipped topologies")
	}
	if got := topologyPattern(catalog, "not-a-topology"); got != "not-a-topology" {
		t.Fatalf("undeclared id = %q", got)
	}
}
