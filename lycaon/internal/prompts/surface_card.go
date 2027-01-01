package prompts

import (
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

var surfaceCardDispatchTools = toolcontract.ClassMembers(toolcontract.ClassStartsWorkerRound)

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
	// Writes is where the turn's tools may change files.
	Writes      StepWrites
	MayDispatch bool
}

// StepWrites is where a turn's tools may change files, as step_writes states it.
type StepWrites string

const (
	StepWritesNone    StepWrites = ""
	StepWritesNamed   StepWrites = "named"
	StepWritesProject StepWrites = "project"
)

// SurfaceReach is what the host admits on a turn with its offered tools.
type SurfaceReach struct {
	// ChangesFiles says that an offered tool may change files.
	ChangesFiles bool
	// EveryPath says that the enforced write scope covers every project path.
	EveryPath bool
}

// CoordinatorSurfaceCardVars derives what a turn may do. A missing label
// suppresses the card even when tools are available.
func CoordinatorSurfaceCardVars(card SurfaceCard, offered []string, reach SurfaceReach) SurfaceCardVars {
	out := SurfaceCardVars{
		Label:         strings.TrimSpace(card.Label),
		Rule:          strings.TrimSpace(card.Rule),
		PublishesText: card.PublishesText,
	}
	switch {
	case reach.ChangesFiles && reach.EveryPath:
		out.Writes = StepWritesProject
	case reach.ChangesFiles:
		out.Writes = StepWritesNamed
	}
	out.MayDispatch = anyPresent(surfaceCardDispatchTools, toolNameSet(offered))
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
