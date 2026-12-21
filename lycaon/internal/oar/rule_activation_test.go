package oar

import (
	"errors"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/toolreach"
)

func requireFreshFacts(t *testing.T, holder *evalHolder, gc *GuardContext) {
	t.Helper()
	got, want := holder.ruleFacts(gc), activation(gc)
	for name, expected := range want {
		if actual, present := got[name]; !present || !reflect.DeepEqual(actual, expected) {
			t.Fatalf("fact %s present=%v got %#v want %#v", name, present, actual, expected)
		}
	}
	for name := range got {
		if _, present := want[name]; !present {
			t.Fatalf("unexpected fact %s", name)
		}
	}
}

// A temporary publication can shadow any catalogue name. Its removal must
// reveal the latest underlying value, including for a changed counter.
func TestRuleFactsAcrossStockScenarios(t *testing.T) {
	for _, rule := range loadStockRules(t).All() {
		check := func(t *testing.T, vars map[string]any) {
			gc := factsToContext(vars)
			gc.ObservationData = vars
			gc.Anchor = rule.Anchor
			gc.Refusals.RefusedSocketPaths = []string{"/tmp/fixture.sock"}
			gc.Refusals.OwnSocketReferences = []string{rule.ID}
			holder := newEvalHolder(gc, nil, nil)
			holder.setCurrentRule(rule)
			requireFreshFacts(t, holder, gc)

			prior := gc.Published
			gc.Published = map[string]any{}
			for _, fact := range FactCatalogue() {
				gc.Published[PublishedFactName(fact.Name)] = nil
			}
			requireFreshFacts(t, holder, gc)
			gc.Published = prior
			counts := reflect.ValueOf(&gc.Counters).Elem()
			for i := range counts.NumField() {
				switch field := counts.Field(i).Addr().Interface().(type) {
				case *int64:
					*field = int64(i + 1)
				case *string:
					*field = rule.ID
				default:
					t.Fatalf("unhandled counter %s of type %T", counts.Type().Field(i).Name, field)
				}
			}
			requireFreshFacts(t, holder, gc)
		}
		t.Run(rule.Qualified(), func(t *testing.T) {
			check(t, nil)
			for _, scenario := range rule.Scenarios {
				t.Run(scenario.ID, func(t *testing.T) {
					check(t, guidance.ScenarioVars(hintEntryForRule(rule), scenario))
				})
			}
		})
	}
}

// Providers can write several domains before reporting failure. A later rule
// must see all those writes, even when it asks for a different fact.
func TestRuleFactsAcrossProviderCompletion(t *testing.T) {
	for _, fact := range FactCatalogue() {
		if fact.Tier != FactTierHost {
			continue
		}
		t.Run(fact.Name, func(t *testing.T) {
			gc := NewGuardContext()
			holder := newEvalHolder(gc, nil, nil)
			holder.setCurrentRule(&Rule{RequiresFacts: []string{fact.PublishedName}})
			requireFreshFacts(t, holder, gc)
			for i, result := range []error{nil, errors.New("incomplete observation")} {
				name := []string{fact.PublishedName, fact.Name}[i]
				gc.RegisterProvider(name, func(gc *GuardContext) error {
					gc.Session.Principal = name
					gc.Session.PrincipalRoles = []string{name}
					gc.Session.SessionPosture = name
					gc.Session.PermissionProfile = name
					gc.Session.Surface = name
					gc.Session.ScratchAvailable = i == 0
					gc.Session.WorkerLeg = i == 0
					gc.ObserveToolCall("command", map[string]any{"need": name})
					gc.DeriveToolClassFacts()
					gc.Reach = toolreach.Offered([]string{"command"}).WithSchemas(map[string]map[string]any{"command": {}})
					gc.ObservationData = map[string]any{fact.Name: name, "maximum": i, "observed": i}
					gc.ObserveCommandOperationReach()
					gc.Source.WorktreeStalePaths = []string{name}
					gc.Source.WorktreeLeftoverPaths = []string{name}
					gc.Source.WorktreeConflictPaths = []string{name}
					gc.Source.ReproducedSourcePath = name
					gc.Source.ReproducedSourceLines = int64(i + 1)
					gc.Source.ReproducedSourceFileLines = int64(i + 3)
					gc.Source.ReproducedSourceStartLine = 1
					gc.Source.ReproducedSourceEndLine = int64(i + 1)
					gc.Counters.CredentialDecisions++
					gc.Published["paintedwolf.argument_schema_tool"] = gc.Invocation.Tool
					gc.Published["paintedwolf.native_operation"] = "read"
					return result
				})
				if err := gc.Ensure(name); !errors.Is(err, result) {
					t.Fatalf("provider %s returned %v, want %v", name, err, result)
				}
				requireFreshFacts(t, holder, gc)
				delete(gc.Published, "paintedwolf.argument_schema_tool")
				delete(gc.Published, "paintedwolf.native_operation")
				requireFreshFacts(t, holder, gc)
			}
		})
	}
}

func TestRuleFactsAcrossScopedObservations(t *testing.T) {
	for _, fact := range FactCatalogue() {
		rule := &Rule{Anchor: AnchorToolPost, When: fact.Name}
		if fact.Class != FactClassDetector && fact.Name != "mcp_schema_matched" {
			continue
		}
		t.Run(fact.Name, func(t *testing.T) {
			gc := NewGuardContext()
			gc.MCP.MCPServerID = fact.Profile
			holder := newEvalHolder(gc, nil, nil)
			holder.setCurrentRule(rule)
			requireFreshFacts(t, holder, gc)
			if fact.Class == FactClassDetector {
				prior := captureDetectorFacts(gc)
				ApplyFindings(gc, []Finding{{Fact: fact.Name, Score: 1, Value: map[string]any{"type": fact.Type}}})
				requireFreshFacts(t, holder, gc)
				delete(gc.Published, fact.Name)
				requireFreshFacts(t, holder, gc)
				restoreDetectorFacts(gc, prior)
				requireFreshFacts(t, holder, gc)
				return
			}
			pipeline := NewGuardPipeline(nil, nil, NewCounterStore())
			pipeline.SetMCPSchemaApply(func(_, _, _ string) (bool, map[string]any, error) {
				return true, map[string]any{fact.Name: fact.Type}, nil
			})
			if err := pipeline.maybeApplyMCPSchema(t.Context(), rule.Anchor, []*Rule{rule}, gc); err != nil || !gc.MCP.MCPSchemaMatched {
				t.Fatalf("schema application matched=%v error=%v", gc.MCP.MCPSchemaMatched, err)
			}
			requireFreshFacts(t, holder, gc)
		})
	}
}

func TestRuleFactsRefreshSourceNavAcrossConsecutiveEvaluations(t *testing.T) {
	gc := NewGuardContext()
	holder := newEvalHolder(gc, nil, nil)
	steps := []struct {
		policy  string
		summary string
	}{
		{policy: "SOURCE_AREA_CONTEXT", summary: "area summary one"},
		{policy: "SOURCE_WRITE_CALLS", summary: "write callers summary two"},
		{policy: "SOURCE_READ_CONTEXT", summary: "read context summary three"},
		{policy: "", summary: ""},
	}
	for i, step := range steps {
		gc.Source.SourceNavPolicy = step.policy
		gc.Source.SourceNavSummary = step.summary
		holder.setCurrentRule(&Rule{
			ID:            step.policy,
			Anchor:        AnchorToolPost,
			RequiresFacts: []string{"paintedwolf.source_nav_policy", "paintedwolf.source_nav_summary"},
		})
		got := holder.ruleFacts(gc)
		if got["paintedwolf.source_nav_policy"] != step.policy || got["paintedwolf.source_nav_summary"] != step.summary {
			t.Fatalf("step %d: got policy=%#v summary=%#v, want %q / %q",
				i, got["paintedwolf.source_nav_policy"], got["paintedwolf.source_nav_summary"], step.policy, step.summary)
		}
		requireFreshFacts(t, holder, gc)
	}
}
