package prompts_test

import (
	"slices"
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
		reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 2, WebSearch: true}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID,
			SurfaceID: "implement_investigate",
			Plan:      toolsurface.Compile(offered, []string{"edit", "jq"}),
			Offered:   offered,
		})
		testutil.FailErr(t, "new reader", err)
		return prompts.BuildCommandGuidanceSnapshot(reader, prompts.CommandGuidanceSnapshotInput{
			ProjectDir: "/workspace/app",
			Posture:    gate.PostureStrict,
		})
	}
	templates, facts := snapshot([]string{"command", "command_output", "wait", "request_tools"})
	if !slices.Contains(templates, "tools/schemas/command.yaml") {
		t.Fatalf("templates = %v, want the command schema", templates)
	}
	for _, key := range prompts.CommandGuidanceFactKeys() {
		if key == "workspace_roots" {
			continue
		}
		if _, ok := facts[key]; !ok {
			t.Errorf("facts missing %q", key)
		}
	}
	if facts["profile_has_command"] != true {
		t.Fatalf("profile_has_command = %#v with command offered", facts["profile_has_command"])
	}
	_, without := snapshot([]string{"wait", "request_tools"})
	if without["profile_has_command"] != false {
		t.Fatalf("profile_has_command = %#v without command", without["profile_has_command"])
	}
	keys := prompts.CommandGuidanceFactKeys()
	for _, wantKey := range []string{"profile_has_task", "runner_capability_request_tools"} {
		if !slices.Contains(keys, wantKey) {
			t.Errorf("CommandGuidanceFactKeys() missing template fact %q", wantKey)
		}
	}
	templateFacts, err := prompts.CommandGuidanceTemplateFacts()
	testutil.FailErr(t, "derive command guidance template facts", err)
	for _, fact := range templateFacts {
		if _, decided := prompts.CommandGuidanceFactRecordDecision(fact); !decided {
			t.Errorf("template fact %q has no diagnostic recording decision", fact)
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
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_investigate",
		Plan:      toolsurface.Compile([]string{"wait"}, nil),
		Offered:   []string{"wait"},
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
		templates, _ := prompts.BuildCommandGuidanceSnapshot(reader, prompts.CommandGuidanceSnapshotInput{AgentType: agent})
		if got := slices.Contains(templates, partial); got != included {
			t.Errorf("%s: snapshot lists %s = %v, template includes it = %v", agent, partial, got, included)
		}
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
