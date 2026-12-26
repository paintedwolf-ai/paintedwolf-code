package runstate

import (
	"strings"
)

func MarkTopologyStage(vars map[string]any, stage, output string) map[string]any {
	vars = CloneVars(vars)
	stages, _ := vars["topology_stages"].(map[string]any)
	if stages == nil {
		stages = map[string]any{}
		vars["topology_stages"] = stages
	}
	entry := map[string]any{"complete": true}
	output = strings.TrimSpace(output)
	if output != "" {
		entry["output"] = output
	}
	stages[stage] = entry
	return vars
}

// TopologyStageOutput returns the recorded output of a completed topology stage.
func TopologyStageOutput(vars map[string]any, stage string) string {
	stage = strings.TrimSpace(stage)
	if stage == "" {
		return ""
	}
	stages, _ := vars["topology_stages"].(map[string]any)
	entry, _ := stages[stage].(map[string]any)
	text, _ := entry["output"].(string)
	return strings.TrimSpace(text)
}

// TopologyStageComplete reports whether stage is marked complete in vars.
func TopologyStageComplete(vars map[string]any, stage string) bool {
	stage = strings.TrimSpace(stage)
	if stage == "" {
		return false
	}
	stages, _ := vars["topology_stages"].(map[string]any)
	entry, _ := stages[stage].(map[string]any)
	complete, _ := entry["complete"].(bool)
	return complete
}

// ClearTopologyStages removes prior completion marks for stages so re-entering
// a phase cannot auto-advance from an earlier visit's mark.
func ClearTopologyStages(vars map[string]any, stages []string) map[string]any {
	if len(stages) == 0 {
		return vars
	}
	existing, _ := vars["topology_stages"].(map[string]any)
	if len(existing) == 0 {
		return vars
	}
	var updated map[string]any
	for _, stage := range stages {
		stage = strings.TrimSpace(stage)
		if stage == "" {
			continue
		}
		if _, ok := existing[stage]; !ok {
			continue
		}
		if updated == nil {
			vars = CloneVars(vars)
			updated = make(map[string]any, len(existing))
			for k, v := range existing {
				updated[k] = v
			}
			vars["topology_stages"] = updated
		}
		delete(updated, stage)
	}
	return vars
}
