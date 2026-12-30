package prompts_test

import (
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func factsFromOffered(t *testing.T, offered []string, webSearch bool) map[string]any {
	t.Helper()
	tools := make(map[string]bool, len(offered))
	for _, name := range offered {
		tools[name] = true
	}
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles: []sandbox.ToolProfile{{
			ID:             "worker",
			Tools:          tools,
			CommandEffects: toolcontract.AllCommandEffects(),
		}},
		RootCount: 1,
		WebSearch: webSearch,
	}, prompts.TurnProjection{
		ProfileID: "worker",
		Plan:      toolsurface.Compile(offered, nil),
		Offered:   offered,
	})
	testutil.FailErr(t, "NewReader", err)
	return reader.Facts()
}

func TestCommandParkFactFollowsProfileAndRequestSchema(t *testing.T) {
	t.Parallel()
	offered := []string{"command", "wait"}
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	for _, profile := range profiles {
		reader, err := prompts.DeclaredReader(nil, profile.ID)
		testutil.FailErr(t, "DeclaredReader", err)
		facts := reader.Facts()
		want := facts["profile_has_command"] == true && facts["profile_has_wait"] == true &&
			slices.Contains(profile.WaitConditions, "process_done")
		if got := facts["profile_can_park_command"]; got != want {
			t.Errorf("profile %q park fact = %v, want %v", profile.ID, got, want)
		}
	}
	if got := factsFromOffered(t, offered, false)["profile_can_park_command"]; got != false {
		t.Errorf("profile without wait conditions park fact = %v, want false", got)
	}
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: []sandbox.ToolProfile{{
		ID: "worker", Tools: map[string]bool{"command": true, "wait": true},
		WaitConditions: []string{"process_done"},
	}}}, prompts.TurnProjection{
		ProfileID: "worker", Plan: toolsurface.Compile(offered, nil), Offered: offered,
		ProjectedSchemas: map[string]map[string]any{"command": {"type": "object"}},
	})
	testutil.FailErr(t, "NewReader", err)
	if got := reader.Facts()["profile_can_park_command"]; got != false {
		t.Errorf("request schema without until_complete park fact = %v, want false", got)
	}
}

func TestHTTPActionVarsFollowOfferedTools(t *testing.T) {
	t.Parallel()
	vars := factsFromOffered(t, []string{"read", "wait"}, true)
	if vars["profile_has_fetch_url"] != false || vars["profile_has_wait"] != true {
		t.Fatalf("vars = %#v", vars)
	}
	disabled := factsFromOffered(t, []string{"fetch_url", "web_search"}, false)
	if disabled["profile_has_fetch_url"] != false || disabled["profile_has_web_search"] != false {
		t.Fatalf("disabled web research still teaches fetch_url: %#v", disabled)
	}
	absent := factsFromOffered(t, []string{"read"}, true)
	if absent["profile_has_fetch_url"] != false {
		t.Fatalf("absent tool advertised: %#v", absent)
	}
}

func loadProfileCapabilityVars(t *testing.T, profileID string) map[string]any {
	t.Helper()
	profile, err := prompts.ToolProfileForAgent(profileAgentForProfile(t, profileID))
	testutil.FailErr(t, "ToolProfileForAgent", err)
	if profile != profileID {
		t.Fatalf("profile %q != %q", profile, profileID)
	}
	reader, err := prompts.DeclaredReader(nil, profileID)
	testutil.FailErr(t, "DeclaredReader", err)
	return reader.Facts()
}

func profileAgentForProfile(t *testing.T, profileID string) string {
	t.Helper()
	switch profileID {
	case "implement":
		return "implementer"
	case "explore_readonly":
		return "path-explorer"
	case "web_research":
		return "web-researcher"
	}
	t.Fatalf("no fixture agent for profile %q", profileID)
	return ""
}

func TestToolProfileCapabilityVarsImplement(t *testing.T) {
	vars := loadProfileCapabilityVars(t, "implement")
	if vars["profile_has_update_progress"] != false {
		t.Fatal("worker must not be taught an unoffered checklist tool")
	}
	if vars["profile_has_command"] != true {
		t.Fatalf("implement must have command: %#v", vars["profile_has_command"])
	}
	// Loadable tools are untaught until they load; the profile says more can load.
	if vars["profile_has_fetch_url"] != false || vars["more_tools_loadable"] != true {
		t.Fatalf("implement must leave loadable HTTP tools untaught until loaded: %#v", vars)
	}
	if vars["profile_has_managed_secrets"] != false {
		t.Fatalf("implement must not teach the managed-secret lifecycle before it loads: %#v", vars)
	}
	if vars["profile_has_source_history"] != true {
		t.Fatalf("implement holds source_history sticky: %#v", vars["profile_has_source_history"])
	}
	// Isolated branches omit VCS metadata and commit tools.
	if vars["profile_has_git_commit"] == true {
		t.Fatalf("implement is isolated and must not have git_commit")
	}
	writeTools, _ := vars["tool_check_write_tools"].([]string)
	if !slices.Contains(writeTools, "command") {
		t.Fatalf("write tools missing command: %v", writeTools)
	}
	surveyTools, _ := vars["tool_check_survey_tools"].([]string)
	for _, want := range []string{"command"} {
		if !slices.Contains(surveyTools, want) {
			t.Fatalf("survey tools missing %q: %v", want, surveyTools)
		}
	}
	for _, retired := range []string{"read", "grep", "find", "list_dir", "jq"} {
		if slices.Contains(surveyTools, retired) {
			t.Fatalf("survey tools still require retired routine schema %q: %v", retired, surveyTools)
		}
	}
	canRequest, _ := vars["profile_can_request"].(map[string]bool)
	for _, retired := range []string{"read", "grep", "find", "list_dir", "jq", "write", "edit", "jq_edit", "summarize", "survey_repo"} {
		if canRequest[retired] {
			t.Errorf("command operation %s is requestable", retired)
		}
	}
	if vars["visual_show_available"] != true || vars["visual_show_terminal"] != true || vars["visual_show_page"] != false {
		t.Fatalf("implement must expose terminals and leave page capture untaught until loaded: %#v", vars)
	}
	// Terminal driving and page tools load on demand; the terminal lifecycle
	// stays eager beside the command leg's sealed one-shot capture.
	if vars["profile_has_capture_page"] != false || vars["profile_has_page_open"] != false || vars["profile_has_terminal_snapshot"] != false {
		t.Fatalf("implement defers terminal driving and page tools until they load: capture=%#v page_open=%#v terminal_snapshot=%#v",
			vars["profile_has_capture_page"], vars["profile_has_page_open"], vars["profile_has_terminal_snapshot"])
	}
	if vars["profile_has_terminal_open"] != true || vars["visual_show_terminal_needs_request"] != false {
		t.Fatalf("implement keeps the terminal lifecycle eager: open=%#v needs_request=%#v",
			vars["profile_has_terminal_open"], vars["visual_show_terminal_needs_request"])
	}
	if vars["profile_has_terminal_capture"] != true {
		t.Fatal("implement command surface must advertise sealed terminal capture")
	}
}

func TestToolProfileCapabilityVarsExploreReadonly(t *testing.T) {
	vars := loadProfileCapabilityVars(t, "explore_readonly")
	if vars["profile_has_scan_drilldown"] != false || vars["more_tools_loadable"] != true {
		t.Fatal("unloaded scan tools stay untaught while the profile says more can load")
	}
	if required, _ := vars["tool_check_scan_drilldown_tools"].([]string); len(required) != 0 {
		t.Fatalf("deferred scans must not fail the eager schema check: %v", required)
	}
	if vars["profile_has_write_tools"] != false {
		t.Fatalf("explore_readonly must not advertise write tools")
	}
	if vars["profile_has_source_history"] != false {
		t.Fatalf("a deferred source_history stays untaught until it loads: %#v", vars["profile_has_source_history"])
	}
	if vars["profile_mutation_capable"] != false {
		t.Fatalf("explore_readonly must not be mutation-capable")
	}
	if vars["profile_has_command"] != true {
		t.Fatalf("explore_readonly must offer read-only command")
	}
	if vars["profile_has_fetch_url"] != false || vars["profile_has_wait"] != true {
		t.Fatalf("explore_readonly HTTP capability flags are wrong: %#v", vars)
	}
	if vars["profile_has_managed_secrets"] != false {
		t.Fatal("read-only profiles must not advertise managed-secret lifecycle tools")
	}
	if vars["profile_has_terminal_capture"] != false {
		t.Fatalf("explore_readonly must not advertise sealed terminal capture")
	}
	surveyTools, _ := vars["tool_check_survey_tools"].([]string)
	if slices.Contains(surveyTools, "write") || slices.Contains(surveyTools, "edit") {
		t.Fatalf("survey tools must be read-only: %v", surveyTools)
	}
	for _, want := range []string{"command"} {
		if !slices.Contains(surveyTools, want) {
			t.Fatalf("explore_readonly survey tools missing %q: %v", want, surveyTools)
		}
	}
	for _, retired := range []string{"read", "grep", "find", "list_dir", "jq"} {
		if slices.Contains(surveyTools, retired) {
			t.Fatalf("explore_readonly survey tools still load retired routine schema %q up front: %v", retired, surveyTools)
		}
	}
	canRequest, _ := vars["profile_can_request"].(map[string]bool)
	for _, retired := range []string{"read", "grep", "find", "list_dir", "jq", "git_status", "git_diff"} {
		if canRequest[retired] {
			t.Errorf("retired routine schema %s is requestable", retired)
		}
	}
	verifyTools, _ := vars["tool_check_verify_tools"].([]string)
	if len(verifyTools) != 0 {
		t.Fatalf("explore_readonly must not list verify tools: %v", verifyTools)
	}
}

func TestAgentMutationCapableByCharacteristic(t *testing.T) {
	if capable, ok := prompts.AgentMutationCapable("implementer"); !ok || !capable {
		t.Fatalf("implementer mutation capable = %v ok=%v", capable, ok)
	}
	if capable, ok := prompts.AgentMutationCapable("repo-researcher"); !ok || capable {
		t.Fatalf("repo-researcher mutation capable = %v ok=%v", capable, ok)
	}
}

func TestToolProfileMutationCapableMatchesAgentCharacteristic(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	byID := map[string]sandbox.ToolProfile{}
	for _, profile := range profiles {
		byID[profile.ID] = profile
	}
	if !prompts.ToolProfileMutationCapable(byID["implement"]) {
		t.Fatal("implement profile must be a write agent")
	}
	if prompts.ToolProfileMutationCapable(byID["explore_readonly"]) {
		t.Fatal("explore_readonly must not be a write agent")
	}
	if prompts.ToolProfileMutationCapable(sandbox.ToolProfile{}) {
		t.Fatal("empty profile must not be a write agent")
	}
}

func TestAgentSurveysProjectTreeByCharacteristic(t *testing.T) {
	surveys, ok := prompts.AgentSurveysProjectTree("path-explorer")
	if !ok || !surveys {
		t.Fatalf("path-explorer surveys = %v ok=%v", surveys, ok)
	}
	surveys, ok = prompts.AgentSurveysProjectTree("plan-reviewer")
	if !ok || !surveys {
		t.Fatalf("plan-reviewer surveys = %v ok=%v", surveys, ok)
	}
	surveys, ok = prompts.AgentSurveysProjectTree("web-researcher")
	if !ok || surveys {
		t.Fatalf("web-researcher surveys = %v ok=%v", surveys, ok)
	}
	surveys, ok = prompts.AgentSurveysProjectTree("implementer")
	if !ok || !surveys {
		t.Fatalf("implementer surveys = %v ok=%v (mutation gate is separate)", surveys, ok)
	}
}

// For every catalog agent: read scouting follows the declared archetype
// property and web research the declared external capability; an agent the
// catalog does not know is neither.
func TestAgentScoutAndResearcherFollowDeclarations(t *testing.T) {
	contract, err := prompts.LoadPersonaContract()
	testutil.FailErr(t, "persona contract", err)
	agents, err := agentdef.LoadEffective()
	testutil.FailErr(t, "agents", err)
	type role struct{ scout, external bool }
	want := map[string]role{"agent-the-catalog-does-not-know": {}}
	for _, agent := range agents {
		def := contract.Agents[agent.ID]
		want[agent.ID] = role{
			scout:    contract.Archetypes[def.Archetype].SurveyEvidenceRequired,
			external: slices.Contains(agent.Capabilities, agentdef.CapabilityExternal),
		}
	}
	for agent, w := range want {
		if got := prompts.AgentIsReadScout(agent); got != w.scout {
			t.Errorf("AgentIsReadScout(%q) = %v, archetype declares %v", agent, got, w.scout)
		}
		if got := prompts.AgentIsWebResearcher(agent); got != w.external {
			t.Errorf("AgentIsWebResearcher(%q) = %v, capability declared %v", agent, got, w.external)
		}
	}
}

func TestToolProfileCapabilityVarsImplementVerify(t *testing.T) {
	vars := loadProfileCapabilityVars(t, "implement")
	verifyTools, _ := vars["tool_check_verify_tools"].([]string)
	if !reflect.DeepEqual(verifyTools, []string{"command", "verify"}) {
		t.Fatalf("implement verify tools = %v want command+verify", verifyTools)
	}
}

func TestToolProfileCapabilityVarsWebResearch(t *testing.T) {
	vars := loadProfileCapabilityVars(t, "web_research")
	if vars["profile_has_command"] != true {
		t.Fatal("web_research reads the records through command")
	}
	mcp, _ := vars["tool_check_scan_drilldown_tools"].([]string)
	if !reflect.DeepEqual(mcp, []string{"scan_query"}) {
		t.Fatalf("web_research must expose only the advisory inventory query: %v", mcp)
	}
}

func TestReaderFactsFromSurfaceTools(t *testing.T) {
	vars := factsFromOffered(t, []string{"command", "survey_repo", "summarize", "code_rewrite"}, true)
	for _, key := range []string{"profile_has_command", "profile_has_survey_repo", "profile_has_summarize", "profile_has_write_tools", "profile_has_code_rewrite"} {
		if vars[key] != true {
			t.Errorf("%s = %v, want true", key, vars[key])
		}
	}
	// Having command is not having a tool that shares its form.
	commandOnly := factsFromOffered(t, []string{"command"}, true)
	if commandOnly["profile_has_summarize"] != false || commandOnly["profile_has_survey_repo"] != false || commandOnly["profile_has_code_rewrite"] != false {
		t.Fatalf("command implied a form tool: %v", commandOnly)
	}
	vars = factsFromOffered(t, []string{"restore_version"}, true)
	if vars["profile_has_write_tools"] != true {
		t.Fatalf("restoration capabilities = %+v", vars)
	}
	pageOnly := factsFromOffered(t, []string{"capture_page", "page_open"}, true)
	if pageOnly["visual_show_available"] != true || pageOnly["visual_show_page"] != true {
		t.Fatalf("page capture must advertise visual_show_page: %+v", pageOnly)
	}
}

func TestPreferNativeAndHostRunnerDerivedFromSurface(t *testing.T) {
	vars := factsFromOffered(t, []string{"write", "command", "terminal_open"}, true)
	if vars["profile_has_command"] != true {
		t.Fatalf("profile_has_command = %v, want true", vars["profile_has_command"])
	}
}

func TestCommandProgressGuidanceFollowsOfferedEffects(t *testing.T) {
	offered := []string{"command", "restore_version", "task", "edit", "jq_edit"}
	vars := factsFromOffered(t, offered, true)
	if got := vars["progress_gated_tools"]; !reflect.DeepEqual(got, []string{"command", "restore_version", "task"}) {
		t.Fatalf("offered progress guidance = %v", got)
	}
	readOnly, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "read-only effects", err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles: []sandbox.ToolProfile{{
			ID: "worker",
			Tools: map[string]bool{
				"command":         true,
				"restore_version": true,
				"task":            true,
				"edit":            true,
				"jq_edit":         true,
			},
			CommandEffects: readOnly,
		}},
	}, prompts.TurnProjection{
		ProfileID: "worker",
		Plan:      toolsurface.Compile(offered, nil),
		Offered:   (toolsurface.Compile(offered, nil)).ImmediateNames(),
	})
	testutil.FailErr(t, "new reader", err)
	vars = reader.Facts()
	if got := vars["progress_gated_tools"]; !reflect.DeepEqual(got, []string{"restore_version", "task"}) {
		t.Fatalf("read-only command progress guidance = %v", got)
	}
}
