package oar

import (
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/mcp/bindings"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
)

var expensiveFacts = map[string]struct{}{
	"paintedwolf.unobserved_cited_paths": {}, "paintedwolf.unobserved_cited_urls": {},
	"paintedwolf.unobserved_cited_handles": {},
	"paintedwolf.claims_completion":        {}, "paintedwolf.has_matching_ledger_job": {},
	"paintedwolf.worker_summary_present":  {},
	"paintedwolf.worker_artifact_present": {},
	"paintedwolf.worktree_stale_paths":    {}, "paintedwolf.worktree_leftover_paths": {},
	"paintedwolf.worktree_conflict_paths":      {},
	"paintedwolf.reproduced_source_lines":      {},
	"paintedwolf.reproduced_source_file_lines": {},
	"paintedwolf.reproduced_source_path":       {},
	"paintedwolf.reproduced_source_start_line": {},
	"paintedwolf.reproduced_source_end_line":   {},
}

func PublishedFactName(name string) string {
	if published := hostPublishedName(name, bareFactTiers[name]); published != "" {
		return published
	}
	return name
}

func TestFactCatalogueMatchesConditionEnvironment(t *testing.T) {
	for _, f := range FactCatalogue() {
		var expr string
		switch f.Type {
		case "bool":
			expr = PublishedFactName(f.Name)
		case "string":
			expr = PublishedFactName(f.Name) + ` == ""`
		case "int":
			expr = PublishedFactName(f.Name) + " >= 0"
		case "double":
			expr = PublishedFactName(f.Name) + " >= 0.0"
		case "list<string>":
			expr = "size(" + PublishedFactName(f.Name) + ") >= 0"
		case "map<string, dyn>", "list<map<string, dyn>>":
			expr = "size(" + PublishedFactName(f.Name) + ") >= 0"
		default:
			t.Fatalf("fact %q has unhandled docs type %q", f.Name, f.Type)
		}
		if err := checkWhenAgainstSpec(expr, nil); err != nil {
			t.Fatalf("catalogued fact %q is unavailable: %v", f.Name, err)
		}
	}
	for _, fn := range ObservationFunctionCatalogue() {
		var expr string
		switch fn.Signature {
		case "(string) -> bool":
			expr = PublishedFactName(fn.Name) + `("x")`
		case "(string) -> string":
			expr = PublishedFactName(fn.Name) + `("x") == ""`
		case "(string) -> int":
			expr = PublishedFactName(fn.Name) + `("x") >= 0`
		default:
			t.Fatalf("function %q has unhandled signature %q", fn.Name, fn.Signature)
		}
		if err := checkWhenAgainstSpec(expr, nil); err != nil {
			t.Fatalf("catalogued function %q is unavailable: %v", fn.Name, err)
		}
	}
}

// Engine counters are exactly the facts whose values follow the counts the
// engine keeps; every other fact ignores them.
func TestFactCatalogueCountersFollowEngineCounts(t *testing.T) {
	counted := NewGuardContext()
	counts := reflect.ValueOf(&counted.Counters).Elem()
	for i := range counts.NumField() {
		if counts.Field(i).Kind() == reflect.Int64 {
			counts.Field(i).SetInt(int64(i + 1))
		}
	}
	zero, moved := bareActivation(NewGuardContext()), bareActivation(counted)
	for _, f := range FactCatalogue() {
		follows := !reflect.DeepEqual(zero[f.Name], moved[f.Name])
		if follows != (f.Class == FactClassEngineCounter) {
			t.Errorf("fact %q has class %q; follows engine counts = %v", f.Name, f.Class, follows)
		}
	}
}

func TestFactCatalogueClassesAreClosed(t *testing.T) {
	for _, f := range FactCatalogue() {
		switch f.Class {
		case FactClassStructural, FactClassEngineCounter:
		case FactClassDetector:
			if f.Tier != FactTierStandard {
				t.Errorf("detector fact %q is %s tier", f.Name, f.Tier)
			}
		default:
			t.Errorf("fact %q has class %q", f.Name, f.Class)
		}
	}
}

// TestFactCatalogue_TypesRendered pins the documented fact types.
func TestFactCatalogue_TypesRendered(t *testing.T) {
	want := map[string]string{
		"tool":           "string",
		"workers_idle":   "bool",
		"secret_matches": "list<map<string, dyn>>",
		"tool_args":      "map<string, dyn>",
	}
	for _, f := range FactCatalogue() {
		if w, ok := want[f.Name]; ok && f.Type != w {
			t.Fatalf("fact %q type = %q want %q", f.Name, f.Type, w)
		}
	}
}

// TestFactCatalogue_LazyAssemblyRecognizesEnvFacts asserts the lazy-assembly
// name set (facts.go catalogueFacts) covers every fact a rule can reference,
// so FactsReferenced cannot silently drop an env-declared fact.
func TestFactCatalogue_LazyAssemblyRecognizesEnvFacts(t *testing.T) {
	var missing []string
	for _, d := range factDecls {
		if _, ok := catalogueFacts[publishedName(d.name, d.tier)]; !ok {
			missing = append(missing, d.name)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("env facts missing from facts.go catalogueFacts: %v", missing)
	}
}

func TestFactCatalogue_PortableFactsMatchOARCopy(t *testing.T) {
	eachDeclaredFact(func(d factDecl) {
		wantPortable := d.tier != FactTierHost
		if got := oarcopy.IsPortableFact(d.name); got != wantPortable {
			t.Errorf("fact %q (tier %q): oarcopy.IsPortableFact = %v, want %v", d.name, d.tier, got, wantPortable)
		}
	})
}

// Facts are observations; the verdict belongs to the rule that reads them.
var verdictFactName = regexp.MustCompile(`(?i)(_violation|_is_ungrounded|_verdict|_decision_code|reject_code)$`)

func TestFactCatalogueHoldsNoVerdictFacts(t *testing.T) {
	facts := FactCatalogue()
	if len(facts) == 0 {
		t.Fatal("fact catalogue is empty")
	}
	for _, f := range facts {
		if verdictFactName.MatchString(f.Name) {
			t.Errorf("catalogue declares verdict-shaped fact %q", f.Name)
		}
	}
}

func TestFactCatalogue_StandardProfilesDerivedAndPublished(t *testing.T) {
	profiles := oarcore.StandardProfiles()
	if len(profiles) == 0 {
		t.Fatal("standard profile catalogue is empty")
	}
	declared := make(map[string]factDecl, len(factDecls))
	for _, d := range factDecls {
		declared[d.name] = d
	}
	for _, profileName := range []string{oarcopy.ProfileFilesystem, oarcopy.ProfileContentSafety, oarcopy.ProfileMCP} {
		_, ok := profiles[profileName]
		if !ok {
			t.Fatalf("missing standard profile %q in oarcore.StandardProfiles()", profileName)
		}
	}
	for profileName, def := range profiles {
		if len(def.Facts) == 0 {
			t.Fatalf("standard profile %q declares no facts", profileName)
		}
		for factName, wantType := range def.Facts {
			got, ok := declared[factName]
			if !ok {
				t.Errorf("standard profile %q fact %q missing from factDecls", profileName, factName)
				continue
			}
			if got.tier != FactTierStandard || got.profile != profileName || got.typ != wantType {
				t.Errorf("fact %q = {tier:%q profile:%q type:%q}, want {tier:%q profile:%q type:%q}",
					factName, got.tier, got.profile, got.typ, FactTierStandard, profileName, wantType)
			}
		}
	}

	if mcpBindingsErr != nil {
		t.Fatalf("MCP standard profile bindings failed registration: %v", mcpBindingsErr)
	}
	registered := registeredMCPBindings()
	if len(registered) == 0 {
		t.Fatal("MCP bindings are empty")
	}
	if _, err := resolveMCPBindings(profiles[oarcopy.ProfileMCP], registered[:len(registered)-1]); err == nil {
		t.Errorf("resolveMCPBindings accepted incomplete MCP binding set")
	}
	if _, err := resolveMCPBindings(profiles[oarcopy.ProfileMCP], append(registeredMCPBindings(), bindMCPString("mcp_undeclared", func(*GuardContext) string { return "" }))); err == nil {
		t.Errorf("resolveMCPBindings accepted undeclared MCP binding")
	}
	wrongTypeBindings := registeredMCPBindings()
	for i, b := range wrongTypeBindings {
		if b.name == "mcp_server_id" {
			wrongTypeBindings[i] = bindMCPBool(b.name, func(*GuardContext) bool { return false })
		}
	}
	if _, err := resolveMCPBindings(profiles[oarcopy.ProfileMCP], wrongTypeBindings); err == nil {
		t.Errorf("resolveMCPBindings accepted value-type mismatch for mcp_server_id")
	}

	cat := &fakeMCPCatalog{
		configured: map[string]bool{"fixture": true, "other": true},
		enabled:    map[string]bool{"fixture": true},
		tools: map[string]struct{ providerID, toolName string }{
			"mcp_fixture_echo": {providerID: "fixture", toolName: "echo"},
		},
	}
	gc := NewGuardContext()
	const tool = "mcp_fixture_echo"
	ObserveMCPStructuralPost(gc, tool, cat, true, "", `{"id":"ISSUE-1","count":3,"state":{"type":"started","name":"In Progress"}}`)
	raw := activation(gc)
	if raw["mcp_call_ok"] != true || raw["mcp_schema_matched"] != false {
		t.Fatal("provider success must not imply a matched schema")
	}
	matched, fields, err := bindings.Apply(extpackstest.MCPBindings(t), gc.MCP.MCPServerID, gc.MCP.MCPToolName, gc.MCP.MCPResultText)
	testutil.FailErr(t, "apply MCP binding", err)
	if !matched || fields["issue_id"] != "ISSUE-1" {
		t.Fatalf("echo schema did not bind: %v", fields)
	}
	gc.MCP.MCPSchemaMatched, gc.MCP.MCPFields = matched, fields
	populated := activation(gc)
	want := map[string]any{
		"mcp_server_id": "fixture", "mcp_tool_name": "echo", "mcp_qualified_tool": tool,
		"mcp_configured_servers": []string{"fixture", "other"}, "mcp_enabled_servers": []string{"fixture"},
		"mcp_server_configured": true, "mcp_server_enabled": true, "mcp_call_ok": true,
		"mcp_error_code": "", "mcp_schema_matched": true, "mcp_result": map[string]any(fields),
	}
	mcp := profiles[oarcopy.ProfileMCP]
	for name := range mcp.Facts {
		expected, known := want[name]
		if got, present := populated[name]; !present || !known || !reflect.DeepEqual(got, expected) {
			t.Errorf("MCP publication %q = %#v, want %#v (profile expectation defined: %v)", name, got, expected, known)
		}
	}

	// Protocol failure and server availability vary independently.
	ObserveMCPStructuralPost(gc, tool, cat, false, "MCP_TOOL_FAILED", "")
	enabledFailure := activation(gc)
	if enabledFailure["mcp_server_enabled"] != true || enabledFailure["mcp_call_ok"] != false ||
		enabledFailure["mcp_schema_matched"] != false || enabledFailure["mcp_error_code"] != "MCP_TOOL_FAILED" ||
		!reflect.DeepEqual(enabledFailure["mcp_result"], map[string]any{}) {
		t.Fatal("enabled server failure changed availability or retained success")
	}

	cat.enabled = map[string]bool{"other": true}
	ObserveMCPStructuralPost(gc, tool, cat, false, "MCP_TOOL_FAILED", "")
	failed := activation(gc)
	want["mcp_server_enabled"], want["mcp_enabled_servers"] = false, []string{"other"}
	want["mcp_call_ok"], want["mcp_error_code"] = false, "MCP_TOOL_FAILED"
	want["mcp_schema_matched"], want["mcp_result"] = false, map[string]any{}
	for name, expected := range want {
		if !reflect.DeepEqual(failed[name], expected) {
			t.Errorf("failed call %q = %#v, want %#v", name, failed[name], expected)
		}
	}
	ObserveMCPStructuralPre(gc, tool, cat)
	pre := activation(gc)
	if pre["mcp_error_code"] != "" || pre["mcp_call_ok"] != false || pre["mcp_server_configured"] != true {
		t.Error("fresh observation retained a prior result or lost server configuration")
	}

	delete(cat.tools, tool)
	delete(cat.configured, "fixture")
	ObserveMCPStructuralPre(gc, tool, cat)
	removed := activation(gc)
	if removed["mcp_server_configured"] != false || removed["mcp_server_enabled"] != false ||
		removed["mcp_server_id"] != "" || removed["mcp_tool_name"] != "" || removed["mcp_qualified_tool"] != tool ||
		!reflect.DeepEqual(removed["mcp_configured_servers"], []string{"other"}) {
		t.Fatal("removed server retained a resolved identity or changed the requested tool")
	}

	// Reject undeclared bare mcp_* publications while respecting host-scoped facts
	// (such as paintedwolf.mcp_probe_in_flight).
	for name := range populated {
		if strings.HasPrefix(name, "mcp_") {
			if _, declared := mcp.Facts[name]; !declared {
				t.Errorf("activation published undeclared MCP fact %q", name)
			}
		}
	}
}
