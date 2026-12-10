package workerruntime

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

// Entering a phase carries the output of the stage bound by the phase that
// leads into it, for every shipped manifest phase, and nothing else.
func TestEnteredTopologyOutputFollowsDeclaredBinding(t *testing.T) {
	reg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "workflowdef.RegistryFromDirs failed", err)
	for key, m := range reg.All() {
		outputs := map[string]any{}
		for _, def := range m.PhaseDefs {
			if def.BindTopologyStage != "" {
				outputs[def.BindTopologyStage] = "output of " + def.ID
			}
		}
		vars := map[string]any{"topology_outputs": outputs}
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
