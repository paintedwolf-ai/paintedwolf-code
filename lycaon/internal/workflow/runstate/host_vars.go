package runstate

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

// SetHumanApprovalHash records the approved blueprint content hash.
func SetHumanApprovalHash(vars map[string]any, hash string) map[string]any {
	return SetHostVar(vars, "human_approval.blueprint_hash", strings.TrimSpace(hash))
}

// SetHumanApprovalIssued records explicit human approval.
func SetHumanApprovalIssued(vars map[string]any, issued bool) map[string]any {
	return SetHostVar(vars, "human_approval.issued", issued)
}

// SetHumanApprovalBlueprintPath binds approval to a blueprint path.
func SetHumanApprovalBlueprintPath(vars map[string]any, path string) map[string]any {
	return SetHostVar(vars, "human_approval.blueprint_path", path)
}

// StampHumanApprovalPhase opens the approval of a phase being entered. An
// earlier phase's approval does not carry over.
func StampHumanApprovalPhase(vars map[string]any, cfg *workflowdef.HumanApprovalConfig, runBlueprintPath string) map[string]any {
	if cfg == nil {
		return vars
	}
	path := filepath.ToSlash(strings.TrimSpace(runBlueprintPath))
	if path == "" {
		path = filepath.ToSlash(strings.TrimSpace(cfg.Blueprint))
	}
	vars = CloneVars(vars)
	conditions.DeleteDotPath(vars, "human_approval.blueprint_hash")
	vars = SetHostVar(vars, "human_approval.active", true)
	vars = SetHostVar(vars, scaffoldvars.HumanApprovalAwaitingSincePath, time.Now().UTC().Format(time.RFC3339Nano))
	if path == "" {
		return vars
	}
	return SetHumanApprovalBlueprintPath(vars, path)
}

const ObligationsVarKey = "obligations"
