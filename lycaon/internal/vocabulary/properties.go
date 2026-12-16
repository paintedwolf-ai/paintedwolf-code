package vocabulary

import (
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
)

// OrchestrationComplete is the leaf a terminal phase completes on; entering
// the phase stamps it.
const OrchestrationComplete = "orchestration_complete"

// Properties are the host behaviours a declared leaf carries. The zero value
// is a leaf with none.
type Properties struct {
	// Evidence is the gate type whose passing record the leaf stands for.
	Evidence evidence.GateType
	// BindsTopologyStage means a phase gating on the leaf must declare
	// bind_topology_stage.
	BindsTopologyStage bool
	// DeliversReport means the phase gating on the leaf delivers the run's
	// report and takes the manifest's report retries.
	DeliversReport bool
	// ConsumesBlueprint means the leaf reads the run's blueprint.
	ConsumesBlueprint bool
}

// leafProperties keys on declaration ids; a family is keyed by its "prefix:*" id.
var leafProperties = map[string]Properties{
	"closeout_gates_passed":     {Evidence: evidence.GateTypeVerify},
	"topology_report_delivered": {DeliversReport: true},
	"topology_stage_complete":   {BindsTopologyStage: true},
	"blueprint_materialized":    {ConsumesBlueprint: true},
	"options_selection_valid":   {ConsumesBlueprint: true},
	"plan_stub_valid":           {ConsumesBlueprint: true},
}

// PropertiesOf returns the declared properties of a vocabulary id, resolving
// a parameterized id to its family.
func PropertiesOf(id string) Properties {
	id = strings.TrimSpace(id)
	if prefix, arg, ok := strings.Cut(id, ":"); ok && arg != "" {
		id = prefix + ":*"
	}
	return leafProperties[id]
}
