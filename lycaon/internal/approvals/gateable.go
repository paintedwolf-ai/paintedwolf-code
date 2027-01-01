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
	KeyRowChange           = "row_change"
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
		if settings.IsCommandToolName(tool) {
			continue
		}
		add(tool)
	}
	add(settings.ApprovalIrreversibleIDs()...)
	add(KeyCommand, KeyCommandDestructive, KeyMCPCall, KeyPathOutsideProject, KeyOutboundSecret, KeyRowChange, FallbackExplanationKey)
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
	if action.Invocation.Row != nil {
		return KeyRowChange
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
	if row := action.Invocation.Row; row != nil {
		vars["tool"], vars["action_label"], vars["if_wrong"] = row.Title, row.Title, row.IfWrong
	}
	if action.Resources.ApprovalCategory == "mcp" && strings.TrimSpace(action.Resources.ApprovalSubject) != "" {
		vars["action_label"] = strings.TrimSpace(action.Resources.ApprovalSubject)
	}
	if vars["command"] == "" {
		vars["command"] = settings.CommandTextFromActionArgs(action.Invocation.Args)
	}
	if len(action.Presentation.Jobs) > 0 {
		vars["jobs"] = strings.Join(action.Presentation.Jobs, ", ")
	}
	if path, read := namedFile(action); path != "" {
		vars["path"], vars["only_read"] = path, read
	}
	return vars
}

// namedFile is the file the action's sentence names, and whether it is only
// read. A file outside the attached folders comes first, then a changed one.
func namedFile(action hitl.ProposedAction) (path string, read bool) {
	best := -1
	for i, file := range action.Invocation.Files {
		if strings.TrimSpace(file) == "" {
			continue
		}
		targets := action.Invocation.NativePathTargets
		reads := i < len(targets) && !targets[i].Write
		rank := 0
		if settings.PathEscapesWorkspace(action.OnlyFile(i)) {
			rank += 2
		}
		if !reads {
			rank++
		}
		if rank > best {
			path, read, best = file, reads, rank
		}
	}
	return path, read
}
