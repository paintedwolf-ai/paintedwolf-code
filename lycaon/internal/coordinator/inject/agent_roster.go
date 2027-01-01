package inject

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/spawn"
)

// Roster exclusion codes match dispatch rejection codes.
const (
	RosterExcludeNotAWorker  = "NOT_A_WORKER"
	RosterExcludeLane        = "AGENT_LANE_MISMATCH"
	RosterExcludeNoWorkspace = "NO_WORKSPACE_ROOTS"
)

// ExcludedAgent records one unavailable declared agent and the structured
// facts explaining why it cannot be dispatched this turn.
type ExcludedAgent struct {
	Name          string
	Code          string
	SurfaceLane   string
	DeclaredLanes []string
}

// AgentRoster is one turn's agent availability.
type AgentRoster struct {
	Facts     RosterFacts
	Declared  []string
	Effective []string
	Excluded  []ExcludedAgent
}

// Offered lists the agents the task schema names, in declared order. It keeps
// the agents an empty project excludes: the first file ends that exclusion, and
// a schema that followed it would lose the cached prompt. The roster text says
// they are off, and a dispatch refuses them by name.
func (r *AgentRoster) Offered() []string {
	passing := make(map[string]bool)
	for _, excluded := range r.Excluded {
		if excluded.Code == policycode.RepoEmptyReadOnlyWorker.String() {
			passing[excluded.Name] = true
		}
	}
	if len(passing) == 0 {
		return append([]string{}, r.Effective...)
	}
	out := []string{}
	for _, name := range r.Declared {
		if passing[name] || slices.Contains(r.Effective, name) {
			out = append(out, name)
		}
	}
	return out
}

// RosterFacts are the measured conditions shared by availability and rendering.
type RosterFacts struct {
	SurfaceID        string
	RootCount        int
	RepoKnownEmpty   bool
	WebSearchEnabled bool
}

// ResolveAgentRoster applies availability filters once per turn. Every filter is
// a predicate over facts the agent declares — topology role, dispatch lanes, and
// the tool surface its profile grants — never over agent ids, so pack-installed
// and bundled agents are admitted on the same terms.
func ResolveAgentRoster(surfaceID string, declared []string, rootCount int, repoKnownEmpty, webSearchEnabled bool) AgentRoster {
	facts := RosterFacts{
		SurfaceID:        surfaceID,
		RootCount:        rootCount,
		RepoKnownEmpty:   repoKnownEmpty,
		WebSearchEnabled: webSearchEnabled,
	}
	roster := AgentRoster{Facts: facts}
	for _, name := range declared {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		roster.Declared = append(roster.Declared, name)
		if excluded, ok := excludeAgent(name, facts); ok {
			roster.Excluded = append(roster.Excluded, excluded)
			continue
		}
		roster.Effective = append(roster.Effective, name)
	}
	return roster
}

// excludeAgent returns the first reason one agent is not dispatchable this turn.
func excludeAgent(name string, facts RosterFacts) (ExcludedAgent, bool) {
	if !agentdef.IsWorker(name) {
		return ExcludedAgent{Name: name, Code: RosterExcludeNotAWorker}, true
	}
	if lane, gated := spawn.LaneForSurface(facts.SurfaceID); gated && !agentdef.ServesLane(name, lane) {
		return ExcludedAgent{
			Name:          name,
			Code:          RosterExcludeLane,
			SurfaceLane:   lane,
			DeclaredLanes: agentdef.LanesFor(name),
		}, true
	}
	if facts.RootCount == 0 && !prompts.AgentRunsWithoutWorkspace(name) {
		return ExcludedAgent{Name: name, Code: RosterExcludeNoWorkspace}, true
	}
	if facts.RepoKnownEmpty && !prompts.KeepSpawnAgentOnEmptyRepo(name) {
		return ExcludedAgent{Name: name, Code: policycode.RepoEmptyReadOnlyWorker.String()}, true
	}
	if !facts.WebSearchEnabled && agentdef.DeclaresAny(name, agentdef.CapabilityExternal) {
		return ExcludedAgent{Name: name, Code: policycode.WebSearchDisabled.String()}, true
	}
	return ExcludedAgent{}, false
}

// ExcludedAgentRows maps exclusions to template rows.
func ExcludedAgentRows(excluded []ExcludedAgent) []map[string]any {
	if len(excluded) == 0 {
		return nil
	}
	rows := make([]map[string]any, len(excluded))
	for i, ex := range excluded {
		rows[i] = map[string]any{
			"name":           ex.Name,
			"code":           ex.Code,
			"surface_lane":   ex.SurfaceLane,
			"declared_lanes": ex.DeclaredLanes,
		}
	}
	return rows
}
