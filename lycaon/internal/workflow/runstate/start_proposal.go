package runstate

import (
	"strings"
)

// ClearWorkflowStartState removes the proposal, the waiting plan or both, or
// returns nil when nothing of that is there.
func ClearWorkflowStartState(vars map[string]any, proposal, waitingPlan bool) map[string]any {
	_, proposed := vars[sessionVarWorkflowStartProposed]
	_, waiting := vars[sessionVarPendingBlueprintLaunchPath]
	proposal, waitingPlan = proposal && proposed, waitingPlan && waiting
	if !proposal && !waitingPlan {
		return nil
	}
	vars = CloneVars(vars)
	if proposal {
		delete(vars, sessionVarWorkflowStartProposed)
	}
	if waitingPlan {
		delete(vars, sessionVarPendingBlueprintLaunchPath)
	}
	return vars
}

func SetPendingBlueprintLaunchPath(vars map[string]any, path string) map[string]any {
	vars = CloneVars(vars)
	path = strings.TrimSpace(path)
	if path == "" {
		delete(vars, sessionVarPendingBlueprintLaunchPath)
		return vars
	}
	vars[sessionVarPendingBlueprintLaunchPath] = path
	delete(vars, sessionVarBlueprintLaunching)
	return vars
}

// BlueprintLaunching marks a chat stored for a launch that has yet to arm it
// with the blueprint or start its workflow.
func BlueprintLaunching(vars map[string]any) map[string]any {
	vars = CloneVars(vars)
	vars[sessionVarBlueprintLaunching] = true
	return vars
}

func PendingBlueprintLaunchPath(vars map[string]any) string {
	if vars == nil {
		return ""
	}
	path, _ := vars[sessionVarPendingBlueprintLaunchPath].(string)
	return strings.TrimSpace(path)
}

func SetWorkflowStartProposal(vars map[string]any, workflowID, version, presetID string) map[string]any {
	vars = CloneVars(vars)
	raw := map[string]any{
		"workflow_id":      strings.TrimSpace(workflowID),
		"workflow_version": strings.TrimSpace(version),
	}
	if strings.TrimSpace(presetID) != "" {
		raw["preset_id"] = strings.TrimSpace(presetID)
	}
	vars[sessionVarWorkflowStartProposed] = raw
	return vars
}

func ProposedWorkflow(vars map[string]any) (workflowID, version string, ok bool) {
	if vars == nil {
		return "", "", false
	}
	raw, _ := vars[sessionVarWorkflowStartProposed].(map[string]any)
	if raw == nil {
		return "", "", false
	}
	workflowID, _ = raw["workflow_id"].(string)
	version, _ = raw["workflow_version"].(string)
	workflowID = strings.TrimSpace(workflowID)
	version = strings.TrimSpace(version)
	if workflowID == "" || version == "" {
		return "", "", false
	}
	return workflowID, version, true
}

const (
	sessionVarWorkflowStartProposed      = "workflow_start_proposed"
	sessionVarPendingBlueprintLaunchPath = "pending_blueprint_launch_path"
	sessionVarBlueprintLaunching         = "blueprint_launching"
	// PendingBlueprintLaunchField addresses the waiting plan in the stored record.
	PendingBlueprintLaunchField = "$." + sessionVarPendingBlueprintLaunchPath
	// BlueprintLaunchingField addresses the mark of a launch in the stored record.
	BlueprintLaunchingField = "$." + sessionVarBlueprintLaunching
)

func ProposedPresetID(vars map[string]any) string {
	raw, _ := vars[sessionVarWorkflowStartProposed].(map[string]any)
	if raw == nil {
		return ""
	}
	id, _ := raw["preset_id"].(string)
	return strings.TrimSpace(id)
}
