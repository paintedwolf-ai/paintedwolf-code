package oar

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/actionenvelope"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
)

// ToolRoute is how a named tool stands on one frozen request.
type ToolRoute struct {
	Status toolreach.Status
	// Retired reports that native programs replaced the tool.
	Retired bool
	// Forms are those programs the request admits for the tool's work.
	Forms []string
	// Formless reports a retired tool that no program replaced directly.
	Formless bool
}

// RouteTool classifies name against the request a reader acts on.
func RouteTool(reach toolreach.Request, name string) ToolRoute {
	forms, retired := toolcontract.RetiredCommandForms(name)
	if !retired && toolcontract.RetiredToCommand(name) {
		retired = true
	}
	admits := reach.Program
	if toolcontract.ChangesFiles(name) {
		admits = reach.ProgramChangesFiles
	}
	admitted := make([]string, 0, len(forms))
	for _, form := range forms {
		if admits(form) {
			admitted = append(admitted, form)
		}
	}
	return ToolRoute{Status: reach.Status(name), Retired: retired, Forms: admitted, Formless: retired && len(forms) == 0}
}

func (gc *GuardContext) setObservationFact(name string, value any) {
	if gc.ObservationData == nil {
		gc.ObservationData = map[string]any{}
	}
	gc.ObservationData[name] = value
}

// setTextActionFacts sorts each tool the response named by the route the
// frozen request leaves for it, so recovery copy offers only calls that exist.
func (gc *GuardContext) setTextActionFacts(action actionenvelope.Observation) {
	callable, loadable, forms := []string{}, []string{}, []string{}
	for _, name := range action.Tools {
		route := RouteTool(gc.Reach, name)
		switch route.Status {
		case toolreach.Callable:
			callable = append(callable, name)
			continue
		case toolreach.Loadable:
			loadable = append(loadable, name)
			continue
		case toolreach.Absent:
		}
		for _, form := range route.Forms {
			if !slices.Contains(forms, form) {
				forms = append(forms, form)
			}
		}
	}
	gc.setObservationFact("offenders_sample", strings.Join(action.Tools, ", "))
	gc.setObservationFact("text_action_fenced", action.Fenced)
	gc.setObservationFact("text_action_callable_tools", callable)
	gc.setObservationFact("text_action_loadable_tools", loadable)
	gc.setObservationFact("text_action_command_forms", forms)
}

// ObserveCommandOperationReach derives command_operation_reachable and
// admitted_command_forms from the occurrence's frozen request reach.
func (gc *GuardContext) ObserveCommandOperationReach() {
	if gc == nil || !gc.Reach.Known() {
		return
	}
	need, _ := gc.ObservationData["need"].(string)
	need = strings.TrimSpace(need)
	if need == "" {
		need, _ = gc.Invocation.ToolArgs["need"].(string)
		need = strings.TrimSpace(need)
	}
	if need == "" {
		PublishRecoveryFact(gc.RecoveryFacts(), KeyCommandOperationReachable, false)
		PublishRecoveryFact(gc.RecoveryFacts(), KeyAdmittedCommandForms, []string{})
		return
	}
	route := RouteTool(gc.Reach, need)
	commandReachable := gc.Reach.Status(toolreach.ProgramTool) != toolreach.Absent
	PublishRecoveryFact(gc.RecoveryFacts(), KeyAdmittedCommandForms, route.Forms)
	PublishRecoveryFact(gc.RecoveryFacts(), KeyCommandOperationReachable, commandReachable && len(route.Forms) > 0)
}
