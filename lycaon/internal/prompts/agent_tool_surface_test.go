package prompts_test

import (
	"context"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func toolProfiles(t *testing.T) []sandbox.ToolProfile {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		t.Fatalf("LoadToolProfiles: %v", err)
	}
	return profiles
}

func TestLoadAgentToolSurfaceExploreReadonly(t *testing.T) {
	root := configlayout.FindModuleRoot()
	schemas, err := toolschema.LoadSchemaDir(filepath.Join(root, "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	if err != nil {
		t.Fatalf("LoadSchemaDir: %v", err)
	}
	hints, err := prompts.LoadHintCodeRows()
	if err != nil {
		t.Fatalf("loadHintCodeRows: %v", err)
	}
	data, err := prompts.LoadAgentToolSurface("explore_readonly", nil, hints, nil, schemas, toolProfiles(t))
	if err != nil {
		t.Fatalf("LoadAgentToolSurface: %v", err)
	}
	if data.ToolProfile != "explore_readonly" {
		t.Fatalf("profile = %q", data.ToolProfile)
	}
	foundCommand := false
	for _, tool := range data.Tools {
		switch tool.Name {
		case "command":
			foundCommand = true
		case "read", "grep", "find", "list_dir", "jq":
			t.Fatalf("explore_readonly loads retired routine schema %s up front", tool.Name)
		}
	}
	requestable := map[string]bool{}
	for _, tool := range data.Requestable {
		requestable[tool.Name] = true
	}
	if !foundCommand {
		t.Fatal("explore_readonly must offer command")
	}
	for _, retired := range []string{"read", "grep", "find", "list_dir", "jq"} {
		if requestable[retired] {
			t.Errorf("retired routine schema %s is requestable", retired)
		}
	}

}

func TestRejectTableInvariantsAcrossProfiles(t *testing.T) {
	root := configlayout.FindModuleRoot()
	schemas, err := toolschema.LoadSchemaDir(filepath.Join(root, "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	if err != nil {
		t.Fatalf("LoadSchemaDir: %v", err)
	}
	hints, err := prompts.LoadHintCodeRows()
	if err != nil {
		t.Fatalf("loadHintCodeRows: %v", err)
	}
	profiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		t.Fatalf("LoadToolProfiles: %v", err)
	}
	if len(profiles) == 0 {
		t.Fatal("no tool profiles loaded")
	}

	// No shipped preventive hint names its tools, so scope one to a tool that
	// only some profiles carry.
	scoped, ok := hints["WRITE_SCOPE_DENIED"]
	if !ok {
		t.Fatal("WRITE_SCOPE_DENIED hint missing")
	}
	scoped.Tools = []string{"task"}
	hints["WRITE_SCOPE_DENIED"] = scoped

	// Reachable hints are declared preventive and name a replacement action.
	expected := make(map[string]bool)
	for code, entry := range hints {
		if !entry.Preventive || entry.Category != "recoverable" {
			continue
		}
		if strings.TrimSpace(entry.Instead) == "" {
			continue
		}
		if strings.Contains(entry.Instead, "{{") || strings.Contains(entry.Instead, "{%") || strings.Contains(entry.Instead, "{#") {
			continue
		}
		expected[code] = true
	}
	if len(expected) == 0 {
		t.Fatal("no preventive recoverable hints found — registry or emit set drifted")
	}

	seen := make(map[string]bool)
	var excludedAny bool
	for _, p := range profiles {
		data, err := prompts.LoadAgentToolSurface(p.ID, nil, hints, nil, schemas, toolProfiles(t))
		if err != nil {
			t.Fatalf("LoadAgentToolSurface(%q): %v", p.ID, err)
		}
		visible := make(map[string]bool, len(data.Tools)+len(data.Requestable))
		for _, tool := range data.Tools {
			visible[tool.Name] = true
		}
		for _, req := range data.Requestable {
			visible[req.Name] = true
		}
		wantProfile := make(map[string]bool)
		for code := range expected {
			tools := hints[code].Tools
			applies := len(tools) == 0
			for _, tool := range tools {
				if tool == "*" || visible[tool] {
					applies = true
					break
				}
			}
			if applies {
				wantProfile[code] = true
			} else {
				excludedAny = true
			}
		}
		gotProfile := make(map[string]bool, len(data.RejectCodes))
		for _, row := range data.RejectCodes {
			if strings.Contains(row.BranchInstruction, "{{") || strings.Contains(row.BranchInstruction, "{%") || strings.Contains(row.BranchInstruction, "{#") {
				t.Fatalf("profile %q leaked a runtime template for %q: %s", p.ID, row.Code, row.BranchInstruction)
			}
			if !hints[row.Code].Preventive {
				t.Fatalf("profile %q surfaces reactive code %q — reactive codes belong in the reject-time envelope, not the prompt table", p.ID, row.Code)
			}
			gotProfile[row.Code] = true
			seen[row.Code] = true
		}
		if missing := keysNotIn(wantProfile, gotProfile); len(missing) > 0 {
			t.Fatalf("profile %q missing applicable reject codes: %v", p.ID, missing)
		}
		if extra := keysNotIn(gotProfile, wantProfile); len(extra) > 0 {
			t.Fatalf("profile %q surfaced reject codes outside its tool set: %v", p.ID, extra)
		}
	}
	if !excludedAny {
		t.Fatal("expected at least one profile to exclude a tool-scoped reject code")
	}

	if missing := keysNotIn(expected, seen); len(missing) > 0 {
		t.Fatalf("preventive codes unreachable from every profile (dead table entries or tool-scope drift): %v", missing)
	}
	if extra := keysNotIn(seen, expected); len(extra) > 0 {
		t.Fatalf("surfaced codes outside the preventive recoverable set: %v", extra)
	}
}

func TestLoadAgentToolSurfaceFiltersRejectCodesByToolSet(t *testing.T) {
	stageMCPWorkerProfile(t)
	hints, err := prompts.LoadHintCodeRowsFromEntries([]hintregistry.Entry{
		{Code: "OFFERED_ONLY", Body: []byte("category: recoverable\npreventive: true\ntools: [read]\ninstead: use read\n")},
		{Code: "REQUESTABLE_ONLY", Body: []byte("category: recoverable\npreventive: true\ntools: [mcp_github_create_pr]\ninstead: request mcp_github_create_pr\n")},
		{Code: "ABSENT_TOOL", Body: []byte("category: recoverable\npreventive: true\ntools: [command]\ninstead: use command\n")},
		{Code: "WILDCARD_TOOL", Body: []byte("category: recoverable\npreventive: true\ntools: [\"*\"]\ninstead: always applies\n")},
		{Code: "UNSCOPED_TOOL", Body: []byte("category: recoverable\npreventive: true\ninstead: unscoped applies\n")},
	})
	testutil.FailErr(t, "LoadHintCodeRowsFromEntries", err)

	data, err := prompts.LoadAgentToolSurface("mcp_worker", []string{"read", "mcp_github_create_pr"}, hints, nil, nil, toolProfiles(t))
	testutil.FailErr(t, "LoadAgentToolSurface", err)

	got := make([]string, 0, len(data.RejectCodes))
	for _, row := range data.RejectCodes {
		got = append(got, row.Code)
	}
	want := []string{"OFFERED_ONLY", "REQUESTABLE_ONLY", "UNSCOPED_TOOL", "WILDCARD_TOOL"}
	if !slices.Equal(got, want) {
		t.Fatalf("RejectCodes = %v, want %v", got, want)
	}
}

func keysNotIn(want, have map[string]bool) []string {
	var out []string
	for k := range want {
		if !have[k] {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func TestRenderAgentToolSurfacePartial(t *testing.T) {
	root := configlayout.FindModuleRoot()
	schemas, err := toolschema.LoadSchemaDir(filepath.Join(root, "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "LoadSchemaDir", err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  toolProfiles(t),
		Schemas:   schemas,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: "implement",
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader", err)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	out, err := engine.Render(context.Background(), prompts.AgentToolSurfacePartialRef, reader.Facts())
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if !strings.Contains(out, "`command`") {
		t.Fatalf("out = %q", out)
	}
	if !strings.Contains(out, "WRITE_SCOPE_DENIED") {
		t.Fatalf("out missing code: %q", out)
	}
}

// Profile fixtures use the embedded catalog overlay.
func stageMCPWorkerProfile(t *testing.T) {
	t.Helper()
	configtest.Overlay(t, map[config.Rel]string{
		config.ToolProfilesDir.Join("mcp_worker.yaml"): "id: mcp_worker\ntools:\n  read: sticky\n  mcp_github_*: true\n",
	})
}

func TestLoadAgentToolSurfaceWildcardDeferredMCP(t *testing.T) {
	stageMCPWorkerProfile(t)

	visible := []string{"read", "request_tools", "mcp_github_create_pr", "mcp_github_list_issues", "future_tool"}
	data, err := prompts.LoadAgentToolSurface("mcp_worker", visible, nil, nil, nil, toolProfiles(t))
	if err != nil {
		t.Fatalf("LoadAgentToolSurface: %v", err)
	}

	var tableNames []string
	for _, tool := range data.Tools {
		tableNames = append(tableNames, tool.Name)
	}
	for _, name := range tableNames {
		if strings.HasPrefix(name, "mcp_github_") || name == "future_tool" {
			t.Fatalf("deferred runtime tool %s must not be in the schema table: %v", name, tableNames)
		}
	}
	if len(data.Requestable) != 3 {
		t.Fatalf("requestable tools = %+v", data.Requestable)
	}

	// A deferred tool the session ledger loaded is offered like a sticky one.
	loaded, err := prompts.LoadAgentToolSurface("mcp_worker", visible, nil, map[string]bool{"mcp_github_create_pr": true}, nil, toolProfiles(t))
	if err != nil {
		t.Fatalf("LoadAgentToolSurface loaded: %v", err)
	}
	offered := false
	for _, tool := range loaded.Tools {
		offered = offered || tool.Name == "mcp_github_create_pr"
	}
	if !offered || len(loaded.Requestable) != 2 {
		t.Fatalf("loaded tool not offered: %+v / %+v", loaded.Tools, loaded.Requestable)
	}
}

func TestLoadAgentToolSurfaceStaticFallbackSkipsPatterns(t *testing.T) {
	stageMCPWorkerProfile(t)
	data, err := prompts.LoadAgentToolSurface("mcp_worker", nil, nil, nil, nil, toolProfiles(t))
	if err != nil {
		t.Fatalf("LoadAgentToolSurface: %v", err)
	}
	for _, tool := range data.Tools {
		if strings.Contains(tool.Name, "*") {
			t.Fatalf("pattern leaked into schema table: %q", tool.Name)
		}
	}
	for _, d := range data.Requestable {
		if strings.Contains(d.Name, "*") {
			t.Fatalf("pattern leaked into the requestable roster: %q", d.Name)
		}
	}
}

func TestRequestableToolsCarryTheEngineOptionText(t *testing.T) {
	root := configlayout.FindModuleRoot()
	schemas, err := toolschema.LoadSchemaDir(filepath.Join(root, "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "LoadSchemaDir", err)
	catalog, err := turnload.LoadCatalog()
	testutil.FailErr(t, "LoadCatalog", err)
	data, err := prompts.LoadAgentToolSurface("implement", nil, nil, nil, schemas, toolProfiles(t))
	testutil.FailErr(t, "LoadAgentToolSurface", err)
	if len(data.Requestable) == 0 {
		t.Fatal("the implement profile defers tools, so the roster must list them")
	}
	for _, row := range data.Requestable {
		meta, ok := schemas.ToolMeta(row.Name)
		if !ok {
			continue
		}
		want := turnload.OptionText(meta.Description, catalog.Turn.Tools.OptionWords)
		if row.Summary != want || row.Summary == "" {
			t.Fatalf("%s summary = %q want the engine's option text %q", row.Name, row.Summary, want)
		}
	}
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  toolProfiles(t),
		Schemas:   schemas,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: "implement",
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader", err)
	vars := reader.Facts()
	if vars["more_tools_loadable"] != true {
		t.Fatalf("more_tools_loadable = %+v", vars["more_tools_loadable"])
	}
	bare, err := prompts.LoadAgentToolSurface("implement", nil, nil, nil, nil, toolProfiles(t))
	testutil.FailErr(t, "LoadAgentToolSurface without schemas", err)
	if len(bare.Requestable) != len(data.Requestable) || bare.Requestable[0].Summary != "" {
		t.Fatalf("without schemas the roster lists bare names: %+v", bare.Requestable)
	}
}
