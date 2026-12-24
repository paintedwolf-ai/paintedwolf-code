package approvals

import (
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/ingestion"
	"github.com/lycaon/lycaon/internal/settings"
)

const (
	// Interaction keys for bounded explanation shapes (not one entry per command).
	KeyCommand             = "command"
	KeyCommandDestructive  = "command_destructive"
	KeyMCPCall             = "mcp_call"
	KeyPathOutsideProject  = "path_outside_project"
	KeyOutboundSecret      = "outbound_secret"
	FallbackExplanationKey = "_unknown"
)

// GateableKeys returns sorted explanation keys that can raise tool_approval checkpoints.
func GateableKeys() []string {
	seen := map[string]struct{}{}
	add := func(keys ...string) {
		for _, k := range keys {
			seen[k] = struct{}{}
		}
	}
	for _, tool := range settings.ApprovalRecoverableIDs() {
		if tool == "command" {
			continue
		}
		add(tool)
	}
	add(settings.ApprovalIrreversibleIDs()...)
	add(KeyCommand, KeyCommandDestructive, KeyMCPCall, KeyPathOutsideProject, KeyOutboundSecret, FallbackExplanationKey)
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ResolveExplanationKey picks the registry entry for an action and tier.
func ResolveExplanationKey(action hitl.ProposedAction, tier settings.ReversibilityTier) string {
	if settings.PathEscapesWorkspace(action) {
		return KeyPathOutsideProject
	}
	tool := strings.TrimSpace(action.Invocation.Tool)
	if settings.IsCommandToolName(tool) {
		if tier == settings.TierIrreversible {
			return KeyCommandDestructive
		}
		return KeyCommand
	}
	if ingestion.IsMCPToolName(tool) {
		return KeyMCPCall
	}
	if tool != "" {
		return tool
	}
	return FallbackExplanationKey
}

// ActionTemplateVars builds approval template data: every invocation argument
// by name, then the host's own keys, which win over a same-named argument.
func ActionTemplateVars(action hitl.ProposedAction) map[string]any {
	vars := make(map[string]any, len(action.Invocation.Args)+5)
	for k, v := range action.Invocation.Args {
		vars[k] = v
	}
	vars["tool"] = strings.TrimSpace(action.Invocation.Tool)
	vars["project"] = strings.TrimSpace(action.Scope.ProjectDir)
	vars["command"] = strings.TrimSpace(action.Presentation.Command)
	vars["action_label"] = strings.TrimSpace(action.Invocation.Tool)
	if action.Resources.ApprovalCategory == "mcp" && strings.TrimSpace(action.Resources.ApprovalSubject) != "" {
		vars["action_label"] = strings.TrimSpace(action.Resources.ApprovalSubject)
	}
	if vars["command"] == "" {
		vars["command"] = settings.CommandTextFromActionArgs(action.Invocation.Args)
	}
	if path := changedPath(action); path != "" {
		vars["path"] = path
	}
	return vars
}

// changedPath is the first file the action changes, or the first it names.
func changedPath(action hitl.ProposedAction) string {
	for _, target := range action.Invocation.NativePathTargets {
		if target.Write {
			return target.Path
		}
	}
	if len(action.Invocation.Files) > 0 {
		return action.Invocation.Files[0]
	}
	return ""
}
