package toolvocabtest_test

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/pkg/api"
)

// An argument is read only where text attributes it to a known tool, and is
// checked against that tool's schema alone: a parameter the schema dropped or
// never had is caught, and the tool's own parameter passes.
func TestUnacceptedArgsChecksArgumentsAttributedToATool(t *testing.T) {
	catalog, err := toolvocab.NewCatalog(&toolschema.Config{}, argProfiles(), toolvocab.Provenance{})
	testutil.FailErr(t, "catalog", err)
	// restore_version's schema as it stands once a timeout_ms parameter is
	// dropped; recall reports none.
	schemas := map[string]map[string]any{
		"restore_version": {
			"type": "object",
			"properties": map[string]any{
				"path":  map[string]any{"type": "string"},
				"mode":  map[string]any{"type": "string", "enum": []any{"diff", "log"}},
				"brief": map[string]any{"type": "boolean"},
			},
		},
	}
	schema := func(tool string) (map[string]any, bool) {
		s, ok := schemas[tool]
		return s, ok
	}
	for name, tc := range map[string]struct {
		text string
		want []toolvocabtest.ArgClaim
	}{
		"call with an unknown argument": {
			text: "Call `restore_version(path=\"a.go\", wait_ms=500)` first.",
			want: []toolvocabtest.ArgClaim{{Tool: "restore_version", Arg: "wait_ms"}},
		},
		"colon form and dotted path": {
			text: "Pass `restore_version(depth: 2)`; `restore_version.since` is ignored.",
			want: []toolvocabtest.ArgClaim{{Tool: "restore_version", Arg: "depth"}, {Tool: "restore_version", Arg: "since"}},
		},
		"accepted arguments":             {text: "Use `restore_version(path=\"a=b\", mode=diff)` or `restore_version.path`."},
		"unknown tool is not attributed": {text: "Call `frobnicate(wait_ms=1)`."},
		"dropped argument": {
			text: "Call `restore_version(path=\"a.go\", timeout_ms=500)`; raise `restore_version.timeout_ms` when slow.",
			want: []toolvocabtest.ArgClaim{{Tool: "restore_version", Arg: "timeout_ms"}},
		},
		"own argument": {text: "Call `restore_version(mode=diff)`."},
		"rejected enum value": {
			text: "Call `restore_version(mode=\"bogus\")`.",
			want: []toolvocabtest.ArgClaim{{Tool: "restore_version", Arg: "mode=bogus"}},
		},
		"type mismatches": {
			text: "Call `restore_version(path={a: 1}, mode=[\"diff\"], brief=\"yes\")` or `restore_version(path=42)`.",
			want: []toolvocabtest.ArgClaim{
				{Tool: "restore_version", Arg: "brief"},
				{Tool: "restore_version", Arg: "mode"},
				{Tool: "restore_version", Arg: "path"},
			},
		},
		"tool without a reported schema": {text: "Call `recall(wait_ms=1)`."},
		"prose parentheses":              {text: "The history (see restore_version) has no arguments here."},
	} {
		t.Run(name, func(t *testing.T) {
			if got := toolvocabtest.UnacceptedArgs(catalog, tc.text, schema); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("UnacceptedArgs = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAttributedClaimsComeFromCallsAndToolPaths(t *testing.T) {
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "catalog for consumers", err)
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	testutil.FailErr(t, "load profiles", err)
	rawSchemas, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	testutil.FailErr(t, "load schemas", err)
	catalog, err := toolvocab.NewCatalog(rawSchemas, profiles, toolvocab.Provenance{})
	testutil.FailErr(t, "new catalog", err)

	baseSchema := func(name string) map[string]any {
		m, ok := rawSchemas.ToolMeta(name)
		if !ok {
			t.Fatalf("missing schema %q", name)
		}
		return tools.ProjectProviderToolMeta(tools.ToolMeta{Name: name, ArgsSchema: m.ArgsSchema}).ArgsSchema
	}

	readOnlyCommand := toolschema.PruneCommandReadOnlySchema(baseSchema("command"))
	webWait := baseSchema("wait")
	webWait["properties"].(map[string]any)["conditions"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)["kind"].(map[string]any)["enum"] = []any{"http_ready", "port_ready"}

	projected := map[string]map[string]any{
		"command":         readOnlyCommand,
		"web_search":      baseSchema("web_search"),
		"wait":            webWait,
		"complete_leg":    baseSchema("complete_leg"),
		"page_open":       baseSchema("page_open"),
		"restore_version": baseSchema("restore_version"),
	}
	offered := map[string]bool{
		"command": true, "web_search": true, "wait": true,
		"complete_leg": true, "page_open": true, "restore_version": true,
	}
	lookup := func(tool string) (map[string]any, bool) {
		s, ok := projected[tool]
		return s, ok
	}

	failingCases := []struct {
		name string
		text string
	}{
		{
			name: "nested wait enum narrowed in complete call",
			text: "Park with `wait(until_complete=true, conditions=[{\"kind\":\"process_done\",\"handles\":[\"<handle>\"]}])`.",
		},
		{
			name: "nested wait enum narrowed in partial call",
			text: "Park with `wait(conditions=[{\"kind\":\"process_done\"}], …)`.",
		},
		{
			name: "conflicting verification boolean on complete_leg",
			text: "Finish with `complete_leg(leg_status=\"complete\", brief=\"done\", verification=true)`.",
		},
		{
			name: "cross-tool capability_request attributed to page_open rejects local_listen",
			text: "Open with `page_open(url=\"http://127.0.0.1:3000\", capability_request={\"local_listen\":{\"ports\":[3000]}})`.",
		},
		{
			name: "cross-tool path argument on web_search not excused by restore_version or page_open",
			text: "Search via `web_search(query=\"Check\", path=\"src/main.go\")`.",
		},
		{
			name: "complete call missing required field",
			text: "Search via `web_search({\"limit\":5})`.",
		},
		{
			name: "complete empty JSON call missing required field",
			text: "Search via `web_search({})`.",
		},
		{
			name: "complete zero-arg call missing required field",
			text: "Search via `web_search()`.",
		},
		{
			name: "tool path the projected schema lacks",
			text: "Set `command.capability_request` on the call.",
		},
		{
			name: "call to a tool the turn does not offer",
			text: "Call `promote_overlay(overlay_id=\"j1\")`.",
		},
		{
			name: "pruned argument in a prohibited call",
			text: "Never call `command(command=\"ls\", socks_proxy=true)`.",
		},
	}
	for _, tc := range failingCases {
		t.Run(tc.name, func(t *testing.T) {
			issues := toolvocabtest.ValidateAttributedClaims(catalog, tc.text, offered, lookup)
			if len(issues) == 0 {
				t.Fatalf("expected schema validation failure for %q, got none", tc.text)
			}
		})
	}

	passingCases := []struct {
		name string
		text string
	}{
		{
			name: "admitted wait http_ready condition with placeholder",
			text: "Park with `wait(timeout_ms=30000, conditions=[{\"kind\":\"http_ready\",\"url\":\"http://127.0.0.1:8080/health\"}])`.",
		},
		{
			name: "complete_leg accepts verification object",
			text: "Finish via `complete_leg(leg_status=\"complete\", brief=\"done\", verification={\"method\":\"targeted\",\"reason\":\"unit tests passed\"})`.",
		},
		{
			name: "complete call with its required field",
			text: "Search with `web_search(query=\"Which target?\")`.",
		},
		{
			name: "argument spans outside a call claim nothing",
			text: "Run `command` with `verification: true`, `secret_use.services`, and `response_type: secret`.",
		},
		{
			name: "partial ellipsis call skips required field check",
			text: "Search via `web_search(…)`.",
		},
		{
			name: "partial JSON ellipsis call skips required field check",
			text: "Search via `web_search({...})`.",
		},
	}
	for _, tc := range passingCases {
		t.Run(tc.name, func(t *testing.T) {
			if issues := toolvocabtest.ValidateAttributedClaims(catalog, tc.text, offered, lookup); len(issues) > 0 {
				t.Fatalf("unexpected validation issues for %q: %+v", tc.text, issues)
			}
		})
	}

	t.Run("UnacceptedArgs rejects empty calls missing required fields", func(t *testing.T) {
		got := toolvocabtest.UnacceptedArgs(catalog, "Search via `web_search({})` or `web_search()`.", lookup)
		want := []toolvocabtest.ArgClaim{
			{Tool: "web_search", Arg: "web_search()"},
			{Tool: "web_search", Arg: "web_search({})"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("UnacceptedArgs = %v, want %v", got, want)
		}
		if partial := toolvocabtest.UnacceptedArgs(catalog, "Search via `web_search(…)` or `web_search({...})`.", lookup); len(partial) != 0 {
			t.Fatalf("partial calls unexpectedly flagged: %v", partial)
		}
	})
}

func argProfiles() []sandbox.ToolProfile {
	return []sandbox.ToolProfile{
		{ID: "explore_readonly", Tools: map[string]bool{"recall": true, "restore_version": true}},
		{ID: "acme_narrow", Tools: map[string]bool{"recall": true}},
	}
}

func TestValidateCallExampleChecksZeroArgAndEmptyListCalls(t *testing.T) {
	schemas := toolschema.ConfigFromEntries(map[string]toolschema.Entry{
		"recall": {
			Description: "Recall",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string"},
					"tags":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				},
				"required": []any{"query"},
			},
		},
		"ping": {
			Description: "Ping",
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
	})
	projRecall := toolschema.ProjectArgsSchema(schemas.Tools["recall"].Schema)
	projPing := toolschema.ProjectArgsSchema(schemas.Tools["ping"].Schema)
	profs := []sandbox.ToolProfile{{ID: "explore_readonly", Tools: map[string]bool{"recall": true, "ping": true}}}
	cat, err := toolvocab.NewCatalog(schemas, profs, toolvocab.Provenance{})
	testutil.FailErr(t, "catalog", err)

	for _, text := range []string{"`recall()`", "`recall({})`"} {
		parsed := toolvocabtest.ParseCallExamples(cat, text)
		if len(parsed) != 1 || len(toolvocabtest.ValidateCallExample(parsed[0], projRecall)) == 0 {
			t.Fatalf("expected %s to fail required query check, got %+v", text, parsed)
		}
	}
	for _, text := range []string{"`recall(query=\"x\", tags=[])`", "`recall(…)`", "`recall({...})`"} {
		parsed := toolvocabtest.ParseCallExamples(cat, text)
		if len(parsed) != 1 || len(toolvocabtest.ValidateCallExample(parsed[0], projRecall)) > 0 {
			t.Fatalf("expected %s to pass, got %+v", text, parsed)
		}
	}
	for _, text := range []string{"`ping()`", "`ping({})`"} {
		parsed := toolvocabtest.ParseCallExamples(cat, text)
		if len(parsed) != 1 || len(toolvocabtest.ValidateCallExample(parsed[0], projPing)) > 0 {
			t.Fatalf("expected zero-arg-permitting %s to pass, got %+v", text, parsed)
		}
	}
}

func TestEvaluateClaimBlockChecksEmptyCallsForHeldAndLoadedTools(t *testing.T) {
	schemas := toolschema.ConfigFromEntries(map[string]toolschema.Entry{
		"web_search": {
			Description: "Search",
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"query": map[string]any{"type": "string"}},
				"required":   []any{"query"},
			},
		},
		"recall": {
			Description: "Recall",
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"query": map[string]any{"type": "string"}},
				"required":   []any{"query"},
			},
		},
		"ping": {
			Description: "Ping",
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		"request_tools": {
			Description: "Load tool",
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"need": map[string]any{"type": "string"}},
				"required":   []any{"need"},
			},
		},
	})
	profs := []sandbox.ToolProfile{{
		ID:    prompts.CoordinatorProfileID,
		Tools: map[string]bool{"web_search": true, "recall": true, "ping": true, "request_tools": true},
	}}
	cat, err := toolvocab.NewCatalog(schemas, profs, toolvocab.Provenance{})
	testutil.FailErr(t, "catalog", err)

	proj := func(name string) map[string]any {
		return toolschema.ProjectArgsSchema(schemas.Tools[name].Schema)
	}
	offered := []string{"web_search", "ping", "request_tools"}
	deferred := []string{"recall"}
	plan := toolsurface.Compile(offered, deferred)
	loaded := map[string]bool{"web_search": true, "ping": true, "request_tools": true}
	projSchemas := map[string]map[string]any{
		"web_search":    proj("web_search"),
		"ping":          proj("ping"),
		"request_tools": proj("request_tools"),
	}
	postSchemas := map[string]map[string]any{
		"recall": proj("recall"),
	}
	r, err := prompts.NewReader(prompts.HostFacts{
		SessionMode: string(api.SessionModeAgent),
		Profiles:    profs,
		Schemas:     schemas,
		RootCount:   1,
	}, prompts.TurnProjection{
		ProfileID:        prompts.CoordinatorProfileID,
		Plan:             readerLoadedPlan(plan, loaded),
		Offered:          readerLoadedOffer(plan, offered, loaded),
		ProjectedSchemas: projSchemas,
	})
	testutil.FailErr(t, "NewReader", err)

	evalCtx := toolvocabtest.ClaimEvaluationContext{
		Catalog: cat,
		Self: toolvocabtest.ActorAuthority{
			Reader:          r,
			Schemas:         projSchemas,
			PostLoadSchemas: postSchemas,
		},
		SessionMode: api.SessionModeAgent,
		Posture:     api.SessionPostureBuild,
	}

	for _, tc := range []struct {
		name     string
		text     string
		wantFail bool
	}{
		{"held zero-arg missing required", "Call `web_search()`.", true},
		{"held empty object missing required", "Call `web_search({})`.", true},
		{"held ellipsis allowed", "Call `web_search(…)`.", false},
		{"held json ellipsis allowed", "Call `web_search({...})`.", false},
		{"held zero-arg tool allowed", "Call `ping()` or `ping({})`.", false},
		{"loaded zero-arg missing required", "Load `request_tools(need=\"recall\")`, then call `recall()`.", true},
		{"loaded empty object missing required", "Load `request_tools(need=\"recall\")`, then call `recall({})`.", true},
		{"loaded ellipsis allowed", "Load `request_tools(need=\"recall\")`, then call `recall(…)`.", false},
		{"loaded valid call allowed", "Load `request_tools(need=\"recall\")`, then call `recall(query=\"x\")`.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viols := toolvocabtest.EvaluateClaimBlock(evalCtx, toolvocabtest.ClaimBlock{
				Label:   tc.name,
				Subject: toolvocabtest.SubjectSelfNow(),
				Text:    tc.text,
			})
			if tc.wantFail && len(viols) == 0 {
				t.Fatalf("expected violation for %q, got none", tc.text)
			}
			if !tc.wantFail && len(viols) > 0 {
				t.Fatalf("unexpected violations for %q: %+v", tc.text, viols)
			}
		})
	}
}
