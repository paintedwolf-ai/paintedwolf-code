package inject

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/spawn"
)

func TestResolveAgentRosterPartitionsDeclared(t *testing.T) {
	declared := spawn.AmbientAllowedAgents()
	roster := ResolveAgentRoster("implement_investigate", declared, 1, false, true)
	if !reflect.DeepEqual(roster.Declared, declared) {
		t.Fatalf("declared = %v want %v", roster.Declared, declared)
	}
	// Effective + excluded partition the declared set exactly.
	seen := map[string]bool{}
	for _, name := range roster.Effective {
		seen[name] = true
	}
	for _, ex := range roster.Excluded {
		if seen[ex.Name] {
			t.Fatalf("agent %q both effective and excluded", ex.Name)
		}
		seen[ex.Name] = true
	}
	for _, name := range declared {
		if !seen[name] {
			t.Fatalf("agent %q dropped without an exclusion row", name)
		}
	}
}

func TestResolveAgentRosterEmptyRepoExcludesWithCode(t *testing.T) {
	declared := spawn.AmbientAllowedAgents()
	open := ResolveAgentRoster("implement_investigate", declared, 1, false, true)
	empty := ResolveAgentRoster("implement_investigate", declared, 1, true, true)
	if len(empty.Effective) >= len(open.Effective) {
		t.Fatalf("empty repo should narrow the roster: %v vs %v", empty.Effective, open.Effective)
	}
	if len(empty.Excluded) == 0 {
		t.Fatal("empty repo must attribute exclusions")
	}
	for _, ex := range empty.Excluded {
		if ex.Code != policycode.RepoEmptyReadOnlyWorker.String() {
			t.Fatalf("exclusion %q code = %q want %q", ex.Name, ex.Code, policycode.RepoEmptyReadOnlyWorker)
		}
	}
}

func TestResolveAgentRosterWebSearchOff(t *testing.T) {
	declared := append(spawn.AmbientAllowedAgents(), "web-researcher")
	roster := ResolveAgentRoster("implement_investigate", declared, 1, false, false)
	for _, name := range roster.Effective {
		if name == "web-researcher" {
			t.Fatal("web-researcher must not be effective with search off")
		}
	}
	found := false
	for _, ex := range roster.Excluded {
		if ex.Name == "web-researcher" {
			found = true
			if ex.Code != policycode.WebSearchDisabled.String() {
				t.Fatalf("code = %q want %q", ex.Code, policycode.WebSearchDisabled)
			}
		}
	}
	if !found {
		t.Fatal("web-researcher exclusion row missing")
	}
}

func TestBuildActiveWorkflowInjectDataUsesRoster(t *testing.T) {
	frame := CoordinatorTurnFrame{
		Roster: &AgentRoster{
			Declared:  []string{"implementer", "repo-researcher"},
			Effective: []string{"implementer"},
			Excluded:  []ExcludedAgent{{Name: "repo-researcher", Code: policycode.RepoEmptyReadOnlyWorker.String()}},
		},
	}
	frame.RunContext.WorkflowID = "wf"
	frame.RunContext.AllowedAgents = []string{"implementer", "repo-researcher"}
	data := BuildActiveWorkflowInjectData(frame)
	if !reflect.DeepEqual(data.AllowedAgents, []string{"implementer"}) {
		t.Fatalf("allowed = %v want effective roster only", data.AllowedAgents)
	}
	if len(data.ExcludedAgents) != 1 || data.ExcludedAgents[0].Code != policycode.RepoEmptyReadOnlyWorker.String() {
		t.Fatalf("excluded = %+v", data.ExcludedAgents)
	}
}

func TestResolveAgentRosterLaneMismatchCarriesLanes(t *testing.T) {
	roster := ResolveAgentRoster(spawn.SurfaceImplementDispatch, []string{"implementer", "plan-writer"}, 1, false, true)
	var found *ExcludedAgent
	for i := range roster.Excluded {
		if roster.Excluded[i].Name == "plan-writer" {
			found = &roster.Excluded[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected plan-writer excluded, got %+v", roster)
	}
	if found.Code != RosterExcludeLane || found.SurfaceLane == "" || len(found.DeclaredLanes) == 0 {
		t.Fatalf("lane exclusion missing structured facts: %+v", found)
	}
	rows := ExcludedAgentRows(roster.Excluded)
	if len(rows) != len(roster.Excluded) {
		t.Fatalf("rows = %d want %d", len(rows), len(roster.Excluded))
	}
	if rows[0]["surface_lane"] != found.SurfaceLane {
		t.Fatalf("row surface_lane = %v want %q", rows[0]["surface_lane"], found.SurfaceLane)
	}
}
