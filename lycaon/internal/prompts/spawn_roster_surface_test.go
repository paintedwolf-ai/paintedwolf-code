package prompts_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/capability"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/spawn"
)

func loadSpawnTestProfiles(t *testing.T) []sandbox.ToolProfile {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		t.Fatalf("LoadToolProfiles: %v", err)
	}
	return profiles
}

func dispatchTestReader(t *testing.T) prompts.Reader {
	t.Helper()
	profiles := loadSpawnTestProfiles(t)
	plan, err := prompts.CompileSurfacePlan("implement_dispatch", 1)
	if err != nil {
		t.Fatalf("CompileSurfacePlan: %v", err)
	}
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_dispatch",
		Plan:      plan,
		Offered:   (plan).ImmediateNames(),
	})
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	return reader
}

func excludedDisclosuresForTest(t *testing.T, data prompts.SpawnRosterData) []prompts.SpawnAgentView {
	t.Helper()
	reg, err := capability.LoadDisclosureRegistry()
	if err != nil {
		t.Fatalf("LoadDisclosureRegistry: %v", err)
	}
	return capability.FilterAgentsForDisclosure(data.NotSpawnableAgents, reg)
}

func spawnRosterTemplateVarsForTest(t *testing.T, data prompts.SpawnRosterData) map[string]any {
	t.Helper()
	return prompts.SpawnRosterTemplateVars(data, excludedDisclosuresForTest(t, data))
}

func TestSpawnRosterRoleVarsSplitByEditAndSkipCoordinator(t *testing.T) {
	data := prompts.SpawnRosterData{SpawnAgents: []prompts.SpawnAgentView{
		{ID: "web-researcher"},
		{ID: "implementer", CanEdit: true},
		{ID: "coordinator", CanEdit: true, SurfaceVariable: true},
		{ID: "path-explorer"},
	}}
	vars := prompts.SpawnRosterRoleVars(data)
	if got := strings.Join(vars["spawn_read_agent_ids"].([]string), ","); got != "path-explorer,web-researcher" {
		t.Fatalf("spawn_read_agent_ids = %q", got)
	}
	if got := strings.Join(vars["spawn_write_agent_ids"].([]string), ","); got != "implementer" {
		t.Fatalf("spawn_write_agent_ids = %q", got)
	}
}

func TestLoadSpawnRosterSurfaceImplementDefault(t *testing.T) {
	data, err := prompts.LoadSpawnRosterSurface(spawn.AmbientAllowedAgents(), spawn.MaxInFlightTaskWorkers, nil, nil, loadSpawnTestProfiles(t))
	if err != nil {
		t.Fatalf("LoadSpawnRosterSurface: %v", err)
	}
	if len(data.SpawnAgents) != len(spawn.AmbientAllowedAgents()) {
		t.Fatalf("spawn agents = %d want %d", len(data.SpawnAgents), len(spawn.AmbientAllowedAgents()))
	}
	if data.MaxInFlight != spawn.MaxInFlightTaskWorkers {
		t.Fatalf("max_in_flight = %d want %d", data.MaxInFlight, spawn.MaxInFlightTaskWorkers)
	}

	var explorer *prompts.SpawnAgentView
	var implementer *prompts.SpawnAgentView
	for i := range data.SpawnAgents {
		switch data.SpawnAgents[i].ID {
		case "path-explorer":
			explorer = &data.SpawnAgents[i]
		case "implementer":
			implementer = &data.SpawnAgents[i]
		}
	}
	if explorer == nil || implementer == nil {
		t.Fatal("missing expected spawn agents")
	}
	if explorer.CanEdit {
		t.Fatal("path-explorer should not can_edit")
	}
	if !implementer.CanEdit {
		t.Fatal("implementer should can_edit")
	}
	if !implementer.CanCommand {
		t.Fatal("implementer must expose command")
	}
	if !explorer.CanCommand {
		t.Fatal("path-explorer must expose read-only command on explore_readonly")
	}
	if !slices.Contains(explorer.EnabledTools, "command") {
		t.Fatalf("path-explorer enabled tools must include command: %v", explorer.EnabledTools)
	}

	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	spawnVars := spawnRosterTemplateVarsForTest(t, data)
	prompts.MergeCoordinatorKickVarsForTools(spawnVars, dispatchTestReader(t))
	spawnOut, err := engine.Render(context.Background(), "inject/implement-spawn.md", spawnVars)
	if err != nil {
		t.Fatalf("Render implement-spawn: %v", err)
	}
	for _, want := range []string{"implementer"} {
		if !strings.Contains(spawnOut, want) {
			t.Fatalf("implement-spawn missing %q", want)
		}
	}

	allowed := map[string]bool{}
	for _, id := range spawn.AmbientAllowedAgents() {
		allowed[id] = true
	}
	for _, a := range data.NotSpawnableAgents {
		if allowed[a.ID] {
			t.Fatalf("not spawnable includes allowed agent %q", a.ID)
		}
	}
	foundPlanWriter := false
	for _, a := range data.NotSpawnableAgents {
		if a.ID == "plan-writer" {
			foundPlanWriter = true
		}
	}
	if !foundPlanWriter {
		t.Fatal("plan-writer should be not spawnable")
	}
}

func TestLoadSpawnRosterSurfaceUnknownAgent(t *testing.T) {
	_, err := prompts.LoadSpawnRosterSurface([]string{"not-a-real-agent"}, 3, nil, nil, loadSpawnTestProfiles(t))
	if err == nil {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadSpawnRosterSurfaceNoAllowedAgents(t *testing.T) {
	data, err := prompts.LoadSpawnRosterSurface(nil, 3, nil, nil, loadSpawnTestProfiles(t))
	if err != nil {
		t.Fatalf("LoadSpawnRosterSurface: %v", err)
	}
	if len(data.SpawnAgents) != 0 {
		t.Fatalf("expected an empty roster, got %d agents", len(data.SpawnAgents))
	}
}

func TestSpawnRosterTemplateVars(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	vars := prompts.SpawnRosterTemplateVars(prompts.SpawnRosterData{
		MaxInFlight: 3,
		SpawnAgents: []prompts.SpawnAgentView{{
			ID:           "path-explorer",
			Name:         "Path Explorer",
			Description:  "Bounded survey",
			ToolProfile:  "explore_readonly",
			EnabledTools: []string{"grep", "read", "find"},
			CanCommand:   false,
			ReadsProject: true,
		}, {
			ID:           "web-researcher",
			Description:  "External sources",
			ToolProfile:  "web_research",
			EnabledTools: []string{"fetch_url", "web_search"},
		}},
	}, nil)
	prompts.MergeCoordinatorKickVarsForTools(vars, dispatchTestReader(t))
	out, err := engine.Render(context.Background(), "inject/implement-spawn.md", vars)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	for _, want := range []string{"path-explorer", "Bounded survey", "(no command)", "(no command; cannot read project files)", "in-flight"} {
		if !strings.Contains(out, want) {
			t.Fatalf("out missing %q: %s", want, out)
		}
	}
	if !strings.Contains(out, "**3**") {
		t.Fatalf("out missing concurrency cap: %s", out)
	}
}

func TestVariableRosterNeedsAnOfferedEditPath(t *testing.T) {
	profiles := loadSpawnTestProfiles(t)
	for _, tc := range []struct {
		name             string
		mutates, canEdit bool
	}{
		{"command", false, false},
		{"command", true, true},
		{"restore_version", false, true},
		{"verify", true, false},
		{"python", true, false},
	} {
		surfaces := map[string]prompts.SpawnToolSurface{
			"implementer": {Tools: []string{tc.name}, CommandMutates: tc.mutates},
		}
		data, err := prompts.LoadSpawnRosterSurface([]string{"implementer"}, 1, surfaces, nil, profiles)
		if err != nil {
			t.Fatalf("load roster for %+v: %v", tc, err)
		}
		view := data.SpawnAgents[0]
		if view.CanEdit != tc.canEdit || view.CanCommand != (tc.name == "command") {
			t.Errorf("unexpected roster authority for %+v: %+v", tc, view)
		}
	}
}
