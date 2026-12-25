package guidance

import (
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// commandRecoveryCounts are the execution counts a program result states; the
// recovery view needs every one of them.
var commandRecoveryCounts = []string{"program_completed_effects", "program_uncertain_effects", "program_executed_children"}

// commandRecoveryView exposes consistent producer-stated execution observations.
func commandRecoveryView(data map[string]any) map[string]any {
	tool, _ := data["tool"].(string)
	if !toolcontract.ProgramResultTool(tool) {
		return nil
	}
	stated, _ := data["command_execution"].(string)
	state := toolcontract.CommandExecution(stated)
	counts := map[string]int64{}
	present := false
	for _, key := range commandRecoveryCounts {
		value, found := data[key]
		if !found {
			continue
		}
		n, ok := oarcopy.CountObservation(value)
		if !ok {
			return nil
		}
		present = true
		counts[key] = n
	}
	switch state {
	case toolcontract.CommandExecutionNotStarted:
		for _, n := range counts {
			if n != 0 {
				return nil
			}
		}
		top, _ := data["diagnostic_top_level"].(bool)
		stage, _ := data["diagnostic_stage"].(string)
		if (top && toolcontract.ProgramDiagnosticStage(stage) == toolcontract.SyntaxDiagnosticStage) || (present && len(counts) == len(commandRecoveryCounts)) {
			return map[string]any{"not_started": true}
		}
	case toolcontract.CommandExecutionObserved, toolcontract.CommandExecutionActive:
		if len(counts) == len(commandRecoveryCounts) {
			hasEffects, present := data["program_has_effect_operations"].(bool)
			if !present {
				hasEffects = counts["program_completed_effects"] > 0 || counts["program_uncertain_effects"] > 0
			}
			view := map[string]any{
				"observed": state == toolcontract.CommandExecutionObserved, "active": state == toolcontract.CommandExecutionActive, "has_effects": hasEffects,
				"completed": counts["program_completed_effects"], "uncertain": counts["program_uncertain_effects"],
				"started": counts["program_executed_children"],
			}
			if unstarted, ok := oarcopy.CountObservation(data["program_unstarted"]); ok && unstarted > 0 {
				view["unstarted"], view["unstarted_more"] = unstarted, unstarted-1
				view["unstarted_text"], view["unstarted_line"] = data["program_unstarted_text"], data["program_unstarted_line"]
			}
			return view
		}
	}
	return nil
}
