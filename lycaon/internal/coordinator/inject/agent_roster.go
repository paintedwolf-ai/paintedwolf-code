package inject

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
)

// ExcludedAgent records one unavailable declared agent and the structured
// facts explaining why it cannot be dispatched this turn.
type ExcludedAgent struct {
	Name string
	// Code is the code that refuses a start of the agent.
	Code policycode.Code
}

// AgentRoster is one turn's agent availability.
type AgentRoster struct {
	Facts     RosterFacts
	Declared  []string
	Effective []string
	Excluded  []ExcludedAgent
}

// Unavailable returns why a start of the agent is refused. An empty project and
// Ask mode are left to the start itself, which measures them when it runs and
// refuses with the same code.
func (r *AgentRoster) Unavailable(agent string) (ExcludedAgent, bool) {
	for _, excluded := range r.Excluded {
		if strings.EqualFold(excluded.Name, strings.TrimSpace(agent)) {
			measured := excluded.Code == policycode.RepoEmptyReadOnlyWorker || excluded.Code == policycode.SessionAskModeActive
			return excluded, !measured
		}
	}
	return ExcludedAgent{}, false
}

// ExcludeWriters leaves out the agents that can change files, as Ask mode does.
func (r *AgentRoster) ExcludeWriters() {
	readers := prompts.ReadOnlyAgents(r.Effective)
	for _, name := range r.Effective {
		if !slices.Contains(readers, name) {
			r.Excluded = append(r.Excluded, ExcludedAgent{Name: name, Code: policycode.SessionAskModeActive})
		}
	}
	r.Effective = readers
}

// RosterFacts are the measured conditions shared by availability and rendering.
type RosterFacts struct {
	SurfaceID        string
	RootCount        int
	RepoKnownEmpty   bool
	WebSearchEnabled bool
}

// ResolveAgentRoster applies availability filters once per turn. Every filter is
// a predicate over facts the agent declares — topology role and the
// tool surface its profile grants — never over agent ids, so pack-installed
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
		return ExcludedAgent{Name: name, Code: policycode.NotAWorker}, true
	}
	if facts.RootCount == 0 && !prompts.AgentRunsWithoutWorkspace(name) {
		return ExcludedAgent{Name: name, Code: policycode.WorkerWorkspaceRequired}, true
	}
	if facts.RepoKnownEmpty && !prompts.KeepSpawnAgentOnEmptyRepo(name) {
		return ExcludedAgent{Name: name, Code: policycode.RepoEmptyReadOnlyWorker}, true
	}
	if !facts.WebSearchEnabled && agentdef.DeclaresAny(name, agentdef.CapabilityExternal) {
		return ExcludedAgent{Name: name, Code: policycode.WebSearchDisabled}, true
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
			"name": ex.Name,
			"code": ex.Code.String(),
		}
	}
	return rows
}

// UnavailableAgentRows maps exclusions that cannot be dispatched at all this turn.
func UnavailableAgentRows(excluded []ExcludedAgent) []map[string]any {
	var rows []map[string]any
	for _, ex := range excluded {
		if ex.Code == policycode.RepoEmptyReadOnlyWorker {
			continue
		}
		rows = append(rows, map[string]any{
			"name": ex.Name,
			"code": ex.Code.String(),
		})
	}
	return rows
}

// FilesOnlyAgentNames lists workers admitted on an empty project only when files are passed.
func FilesOnlyAgentNames(excluded []ExcludedAgent) []string {
	var names []string
	for _, ex := range excluded {
		if ex.Code == policycode.RepoEmptyReadOnlyWorker {
			names = append(names, ex.Name)
		}
	}
	return names
}
