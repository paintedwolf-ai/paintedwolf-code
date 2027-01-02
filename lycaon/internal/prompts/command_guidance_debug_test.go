package prompts_test

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

// The debug snapshot carries every command guidance fact and follows whether
// command is offered.
func TestCommandGuidanceSnapshotFollowsOfferedCommand(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	snapshot := func(offered []string) ([]string, map[string]any) {
		reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 2, WebSearch: true, SessionMode: "agent"}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID,
			SurfaceID: "implement_investigate",
			Plan:      toolsurface.Compile(offered, []string{"edit", "jq"}),
			Offered:   offered,
		})
		testutil.FailErr(t, "new reader", err)
		templates, facts, err := prompts.BuildCommandGuidanceSnapshot(reader, prompts.CommandGuidanceSnapshotInput{
			ProjectDir: "/workspace/app",
			Posture:    gate.PostureStrict,
		})
		testutil.FailErr(t, "build snapshot", err)
		return templates, facts
	}
	templates, facts := snapshot([]string{"command", "request_tools"})
	// The runner unit follows command and includes the grammar partial.
	for _, want := range []string{"tools/schemas/command.yaml", "partials/temporary-storage.md", "partials/capability-request-grammar.md", "units/runner-operating-procedure.md"} {
		if !slices.Contains(templates, want) {
			t.Fatalf("templates = %v, want %s", templates, want)
		}
	}
	keys, err := prompts.CommandGuidanceFactKeys()
	testutil.FailErr(t, "fact keys", err)
	for _, key := range keys {
		if key == "workspace_roots" {
			continue
		}
		if _, ok := facts[key]; !ok {
			t.Errorf("facts missing %q", key)
		}
	}
	if facts["command_runs_programs"] != true {
		t.Fatalf("command_runs_programs = %#v with command offered", facts["command_runs_programs"])
	}
	withoutTemplates, without := snapshot([]string{"web_search", "request_tools"})
	if slices.Contains(withoutTemplates, "units/runner-operating-procedure.md") {
		t.Fatalf("templates = %v without command", withoutTemplates)
	}
	if without["command_runs_programs"] != false {
		t.Fatalf("command_runs_programs = %#v without command", without["command_runs_programs"])
	}
}

// A fact that a template starts to refer to is recorded without a second list to
// extend: read directly, through an include, or as a member of a family. Names
// that the template binds itself are not facts.
func TestCommandGuidanceFactsFollowTheTemplates(t *testing.T) {
	const partial = "partials/temporary-storage.md"
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "catalog", err)
	id, unit, ok := prompts.ResolveCatalogTemplateUnit(eff, partial)
	if !ok {
		t.Fatalf("%s is not in the stock catalog", partial)
	}
	changed := *eff
	changed.Revision += "-with-more-facts"
	changed.Loaded = maps.Clone(eff.Loaded)
	unit.Content = []byte(`{% for row in fact_listed %}{{ row }}{% if fact_in_loop %}x{% endif %}{% endfor %}{% if can_run.example %}x{% elif fact_other %}y{% endif %}`)
	changed.Loaded[id] = unit
	previous := extpacks.Active()
	t.Cleanup(func() { extpacks.SetActive(previous) })
	extpacks.SetActive(&changed)

	facts, err := prompts.ExtractCommandGuidanceFacts(map[string]any{
		"fact_listed":  []string{"a"},
		"fact_in_loop": true,
		"fact_other":   false,
		"fact_unused":  true,
		"row":          "not a fact",
		"can_run":      map[string]bool{"example": true, "unused": true},
	})
	testutil.FailErr(t, "extract facts", err)
	want := map[string]any{"fact_listed": []string{"a"}, "fact_in_loop": true, "fact_other": false, "can_run.example": true}
	for key, value := range want {
		if !reflect.DeepEqual(facts[key], value) {
			t.Errorf("fact %s = %#v, want %#v", key, facts[key], value)
		}
	}
	for _, key := range []string{"fact_unused", "row", "can_run", "can_run.unused"} {
		if value, recorded := facts[key]; recorded {
			t.Errorf("recorded %s = %#v, which no template refers to", key, value)
		}
	}
}

// For every catalog agent, the snapshot lists the sandbox-confinement partial
// exactly when the agent's own system prompt template includes it; an agent
// the catalog does not know lists it never.
func TestCommandGuidanceSnapshotConfinementFollowsAgentTemplate(t *testing.T) {
	const partial = "partials/sandbox-confinement.md"
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1, SessionMode: "agent"}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_investigate",
		Plan:      toolsurface.Compile([]string{"web_search"}, nil),
		Offered:   []string{"web_search"},
	})
	testutil.FailErr(t, "new reader", err)
	agents, err := agentdef.LoadEffective()
	testutil.FailErr(t, "load agents", err)
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "catalog", err)
	want := map[string]bool{"agent-the-catalog-does-not-know": false}
	for _, agent := range agents {
		want[agent.ID] = false
		if _, unit, ok := prompts.ResolveCatalogTemplateUnit(eff, agent.SystemPromptTemplate); ok {
			tree, err := pongoplain.ParseTemplateTree(string(unit.Content))
			testutil.FailErr(t, agent.ID+" template", err)
			want[agent.ID] = includesRef(tree.Nodes, partial)
		}
	}
	for agent, included := range want {
		templates, _, err := prompts.BuildCommandGuidanceSnapshot(reader, prompts.CommandGuidanceSnapshotInput{AgentType: agent})
		testutil.FailErr(t, agent+" snapshot", err)
		if got := slices.Contains(templates, partial); got != included {
			t.Errorf("%s: snapshot lists %s = %v, template includes it = %v", agent, partial, got, included)
		}
	}

	// A template that is gone is named instead of leaving a short list behind.
	damaged := *eff
	damaged.Revision += "-without-partial"
	damaged.Loaded = maps.Clone(eff.Loaded)
	id, _, ok := prompts.ResolveCatalogTemplateUnit(eff, partial)
	if !ok {
		t.Fatalf("%s is not in the stock catalog", partial)
	}
	delete(damaged.Loaded, id)
	previous := extpacks.Active()
	t.Cleanup(func() { extpacks.SetActive(previous) })
	extpacks.SetActive(&damaged)
	_, _, err = prompts.BuildCommandGuidanceSnapshot(reader, prompts.CommandGuidanceSnapshotInput{AgentType: "implementer"})
	if err == nil || !strings.Contains(err.Error(), partial) {
		t.Fatalf("snapshot with a missing template: err = %v, want %s named", err, partial)
	}
}

func includesRef(nodes []*pongoplain.TemplateNode, ref string) bool {
	found := false
	var walk func([]*pongoplain.TemplateNode)
	walk = func(nodes []*pongoplain.TemplateNode) {
		for _, n := range nodes {
			found = found || (n.Kind == pongoplain.NodeInclude && n.IncludeRef == ref)
			for _, br := range n.Branches {
				walk(br.Body)
			}
			walk(n.Body)
			walk(n.EmptyBody)
		}
	}
	walk(nodes)
	return found
}
