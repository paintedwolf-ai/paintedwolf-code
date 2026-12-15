package oar

import (
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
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
	zero, moved := mustActivation(t, NewGuardContext()), mustActivation(t, counted)
	for _, f := range FactCatalogue() {
		name := PublishedFactName(f.Name)
		follows := !reflect.DeepEqual(zero[name], moved[name])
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
	declared := make(map[string]factDecl, len(factDecls))
	for _, d := range factDecls {
		declared[d.name] = d
	}
	for _, profileName := range []string{oarcopy.ProfileFilesystem, oarcopy.ProfileContentSafety, oarcopy.ProfileMCP} {
		def, ok := profiles[profileName]
		if !ok {
			t.Fatalf("missing standard profile %q in oarcore.StandardProfiles()", profileName)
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
	if _, err := resolveMCPBindings(profiles[oarcopy.ProfileMCP], registeredMCPBindings()[:1]); err == nil {
		t.Errorf("resolveMCPBindings accepted incomplete MCP binding set")
	}
	if _, err := resolveMCPBindings(profiles[oarcopy.ProfileMCP], append(registeredMCPBindings(), bindMCPString("mcp_undeclared", func(*GuardContext) string { return "" }))); err == nil {
		t.Errorf("resolveMCPBindings accepted undeclared MCP binding")
	}
	wrongTypeBindings := registeredMCPBindings()
	wrongTypeBindings[0] = bindMCPBool("mcp_server_id", func(*GuardContext) bool { return false })
	if _, err := resolveMCPBindings(profiles[oarcopy.ProfileMCP], wrongTypeBindings); err == nil {
		t.Errorf("resolveMCPBindings accepted value-type mismatch for mcp_server_id")
	}

	gc := NewGuardContext()
	gc.MCP.MCPServerID = "srv-alpha"
	gc.MCP.MCPToolName = "lookup"
	gc.MCP.MCPQualifiedTool = "srv-alpha.lookup"
	gc.MCP.MCPServerConfigured = true
	gc.MCP.MCPServerEnabled = true
	gc.MCP.MCPCallOK = true
	gc.MCP.MCPErrorCode = "none"
	gc.MCP.MCPSchemaMatched = true
	gc.MCP.MCPFields = map[string]any{"ok": true}

	published, err := ProjectActivation(gc)
	if err != nil {
		t.Fatalf("ProjectActivation(gc): %v", err)
	}
	mcpProfile := profiles[oarcopy.ProfileMCP]
	for factName, wantType := range mcpProfile.Facts {
		val, ok := published[factName]
		if !ok {
			t.Errorf("activation publisher omitted MCP standard profile fact %q", factName)
			continue
		}
		switch wantType {
		case oarcore.TypeString:
			if _, ok := val.(string); !ok {
				t.Errorf("published %q has Go type %T, want string", factName, val)
			}
		case oarcore.TypeBool:
			if _, ok := val.(bool); !ok {
				t.Errorf("published %q has Go type %T, want bool", factName, val)
			}
		case oarcore.TypeInt:
			if _, ok := val.(int64); !ok {
				t.Errorf("published %q has Go type %T, want int64", factName, val)
			}
		case oarcore.TypeDouble:
			if _, ok := val.(float64); !ok {
				t.Errorf("published %q has Go type %T, want float64", factName, val)
			}
		case oarcore.TypeListString:
			if _, ok := val.([]string); !ok {
				t.Errorf("published %q has Go type %T, want []string", factName, val)
			}
		case oarcore.TypeMap:
			if _, ok := val.(map[string]any); !ok {
				t.Errorf("published %q has Go type %T, want map[string]any", factName, val)
			}
		case oarcore.TypeListMap:
			if _, ok := val.([]map[string]any); !ok {
				t.Errorf("published %q has Go type %T, want []map[string]any", factName, val)
			}
		}
	}
	if got := published["mcp_server_id"]; got != "srv-alpha" {
		t.Errorf("published mcp_server_id = %v, want srv-alpha", got)
	}
	if got := published["mcp_qualified_tool"]; got != "srv-alpha.lookup" {
		t.Errorf("published mcp_qualified_tool = %v, want srv-alpha.lookup", got)
	}
	for key := range published {
		if strings.HasPrefix(key, "mcp_") {
			if _, ok := mcpProfile.Facts[key]; !ok {
				t.Errorf("activation publisher emitted undeclared MCP key %q", key)
			}
		}
	}
}
