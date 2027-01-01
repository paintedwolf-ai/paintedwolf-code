package prompts

import (
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

var surfaceCardDispatchTools = toolcontract.ClassMembers(toolcontract.ClassStartsWorkerRound)

const surfaceCardMaxEnumerated = 8

// SurfaceCard is one surface's catalog row as the turn prompt reads it.
type SurfaceCard struct {
	Label string
	Rule  string
	// PublishesText says valid text accompanying tool calls reaches the user.
	PublishesText bool
}

// SurfaceCardVars are the facts partials/coordinator-surface-card.md and
// partials/coordinator-text-and-citations.md render.
type SurfaceCardVars struct {
	Label         string
	Rule          string
	PublishesText bool
	MayEdit       bool
	MayRun        bool
	MayDispatch   bool
	// OnlyTools enumerates offered tools when no rule or capability summarizes them.
	OnlyTools []string
}

// CoordinatorSurfaceCardVars derives what a turn may do. commandMutates says its
// commands may change files and productWrites that those may be project files. A
// missing label suppresses the card even when tools are available.
func CoordinatorSurfaceCardVars(card SurfaceCard, offered []string, commandMutates, productWrites bool) SurfaceCardVars {
	out := SurfaceCardVars{
		Label:         strings.TrimSpace(card.Label),
		Rule:          strings.TrimSpace(card.Rule),
		PublishesText: card.PublishesText,
	}
	offeredSet := toolNameSet(offered)
	out.MayRun = offeredSet[toolcontract.ToolCommand] && commandMutates
	out.MayEdit = productWrites && (out.MayRun || offeredSet[toolcontract.ToolRestoreVersion])
	out.MayDispatch = anyPresent(surfaceCardDispatchTools, offeredSet)

	if !out.MayEdit && !out.MayRun && !out.MayDispatch && out.Rule == "" {
		if names := presentNames(offered, offeredSet); len(names) > 0 && len(names) <= surfaceCardMaxEnumerated {
			out.OnlyTools = names
		}
	}
	return out
}

func anyPresent(names []string, set map[string]bool) bool {
	for _, name := range names {
		if set[name] {
			return true
		}
	}
	return false
}

// presentNames returns offered names in roster order, minus the ambient tools
// every surface carries.
func presentNames(offered []string, set map[string]bool) []string {
	out := make([]string, 0, len(offered))
	for _, name := range offered {
		name = strings.TrimSpace(name)
		if name == "" || name == toolcontract.ToolRecall || !set[name] {
			continue
		}
		out = append(out, name)
	}
	return out
}
