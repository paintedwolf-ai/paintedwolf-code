package oar

import (
	"context"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/mcp/bindings"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
)

func TestMCPFieldAccessors(t *testing.T) {
	list := extpackstest.MCPBindings(t)

	gc := NewGuardContext()
	gc.MCP.MCPServerID = "fixture"
	gc.MCP.MCPToolName = "echo"
	gc.MCP.MCPResultText = `{"id":"ISSUE-1","count":3,"state":{"type":"started","name":"In Progress"}}`
	matched, fields, err := bindings.Apply(list, "fixture", "echo", gc.MCP.MCPResultText)
	testutil.FailErr(t, "Apply", err)
	if !matched {
		t.Fatal("expected match")
	}
	gc.MCP.MCPSchemaMatched = matched
	gc.MCP.MCPFields = fields

	ok, err := EvaluateCondition(`mcp_schema_matched && mcp_result.issue_id == "ISSUE-1" && mcp_field_bool("is_started") && mcp_field_int("item_count") == 3`, gc)
	testutil.FailErr(t, "eval", err)
	if !ok {
		t.Fatal("expected fire")
	}
}

func TestLazyMCPSchemaApplyOnPost(t *testing.T) {
	list := extpackstest.MCPBindings(t)

	when := `mcp_schema_matched && mcp_result.issue_id == "ISSUE-1"`
	rs := NewRuleSet([]*Rule{{
		SpecVersion: "1.0", ID: "MCP_SCHEMA_TEST", Kind: KindPolicy,
		Anchor: AnchorToolPost, When: when,
		Effect: oarcore.EffectWarn, Enforcement: "enforce", OnError: "fail_closed",
	}})
	pipeline := NewGuardPipeline(rs, nil, NewCounterStore())
	pipeline.EnableAnchor(AnchorToolPost)
	pipeline.SetMCPBindingsFor(func(context.Context, string) []bindings.Binding { return list })

	calls := 0
	pipeline.SetMCPSchemaApply(func(providerID, toolName, resultText string) (bool, map[string]any, error) {
		calls++
		matched, fields, err := bindings.Apply(list, providerID, toolName, resultText)
		if fields == nil {
			return matched, nil, err
		}
		out := make(map[string]any, len(fields))
		for k, v := range fields {
			out[k] = v
		}
		return matched, out, err
	})

	gc := NewGuardContext()
	gc.Invocation.Tool = "mcp_fixture_echo"
	gc.MCP.MCPServerID = "fixture"
	gc.MCP.MCPToolName = "echo"
	gc.MCP.MCPResultText = `{"id":"ISSUE-1","count":1,"state":{"type":"started","name":"x"}}`

	res, err := pipeline.EvaluateBlock(context.Background(), AnchorToolPost, gc)
	testutil.FailErr(t, "EvaluateBlock", err)
	if calls != 1 {
		t.Fatalf("Apply calls=%d want 1", calls)
	}
	if !gc.MCP.MCPSchemaMatched {
		t.Fatal("expected schema matched")
	}
	if res == nil || res.Decision == nil {
		t.Fatal("expected decision")
	}
}

func TestLazyMCPSchemaSkippedWithoutRefs(t *testing.T) {
	list := extpackstest.MCPBindings(t)

	when := `mcp_server_id == "fixture" && mcp_call_ok`
	rs := NewRuleSet([]*Rule{{
		SpecVersion: "1.0", ID: "MCP_STRUCT_ONLY", Kind: KindPolicy,
		Anchor: AnchorToolPost, When: when,
		Effect: oarcore.EffectWarn, Enforcement: "enforce", OnError: "fail_closed",
	}})
	pipeline := NewGuardPipeline(rs, nil, NewCounterStore())
	pipeline.EnableAnchor(AnchorToolPost)
	pipeline.SetMCPBindingsFor(func(context.Context, string) []bindings.Binding { return list })

	calls := 0
	pipeline.SetMCPSchemaApply(func(providerID, toolName, resultText string) (bool, map[string]any, error) {
		calls++
		return bindings.Apply(list, providerID, toolName, resultText)
	})

	gc := NewGuardContext()
	gc.Invocation.Tool = "mcp_fixture_echo"
	gc.MCP.MCPServerID = "fixture"
	gc.MCP.MCPToolName = "echo"
	gc.MCP.MCPCallOK = true
	gc.MCP.MCPResultText = `{"id":"ISSUE-1","count":1,"state":{"type":"started","name":"x"}}`

	_, err := pipeline.EvaluateBlock(context.Background(), AnchorToolPost, gc)
	testutil.FailErr(t, "EvaluateBlock", err)
	if calls != 0 {
		t.Fatalf("Apply should be skipped, calls=%d", calls)
	}
	if gc.MCP.MCPSchemaMatched {
		t.Fatal("schema matched must stay false when skipped")
	}
}

func TestLazyMCPSchemaNeverOnPreInvoke(t *testing.T) {
	list := extpackstest.MCPBindings(t)

	when := `mcp_schema_matched`
	rs := NewRuleSet([]*Rule{{
		SpecVersion: "1.0", ID: "MCP_PRE_SCHEMA", Kind: KindPolicy,
		Anchor: AnchorToolPreInvoke, When: when,
		Effect: oarcore.EffectBlock, Enforcement: "enforce", OnError: "fail_closed",
	}})
	pipeline := NewGuardPipeline(rs, nil, NewCounterStore())
	pipeline.EnableAnchor(AnchorToolPreInvoke)
	pipeline.SetMCPBindingsFor(func(context.Context, string) []bindings.Binding { return list })

	calls := 0
	pipeline.SetMCPSchemaApply(func(providerID, toolName, resultText string) (bool, map[string]any, error) {
		calls++
		return true, map[string]any{"x": true}, nil
	})

	gc := NewGuardContext()
	gc.MCP.MCPServerID = "fixture"
	gc.MCP.MCPToolName = "echo"
	gc.MCP.MCPResultText = `{"id":"x"}`

	_, err := pipeline.EvaluateBlock(context.Background(), AnchorToolPreInvoke, gc)
	testutil.FailErr(t, "EvaluateBlock", err)
	if calls != 0 {
		t.Fatalf("pre-invoke must not Apply, calls=%d", calls)
	}
}

func TestGoldenFixtureWidgetCondition(t *testing.T) {
	list := extpackstest.MCPBindings(t)
	matched, fields, err := bindings.Apply(list, "fixture", "widget", `{"status":"ready","count":2}`)
	testutil.FailErr(t, "Apply", err)
	if !matched {
		t.Fatal("expected match")
	}
	gc := NewGuardContext()
	gc.MCP.MCPSchemaMatched = matched
	gc.MCP.MCPFields = fields
	when := `mcp_schema_matched && mcp_field_bool("is_ready")`
	ok, err := EvaluateCondition(when, gc)
	testutil.FailErr(t, "eval", err)
	if !ok {
		t.Fatal("expected Decision 6-style true")
	}

	matchedBad, fieldsBad, err := bindings.Apply(list, "fixture", "widget", `{"nope":true}`)
	testutil.FailErr(t, "Apply bad", err)
	gc2 := NewGuardContext()
	gc2.MCP.MCPSchemaMatched = matchedBad
	gc2.MCP.MCPFields = fieldsBad
	ok, err = EvaluateCondition(when, gc2)
	testutil.FailErr(t, "eval bad", err)
	if ok {
		t.Fatal("wrong JSON must not fire")
	}
}

func TestMCPResultMembersReadByType(t *testing.T) {
	gc := NewGuardContext()
	gc.MCP.MCPFields = map[string]any{"ok": true, "count": float64(3), "ratio": 3.5, "label": "three"}
	for condition, want := range map[string]bool{
		`mcp_field_bool("ok")`:          true,
		`mcp_field_int("count") == 3`:   true,
		`mcp_field_int("missing") == 0`: true,
		`mcp_field_bool("missing")`:     false,
	} {
		got, err := EvaluateCondition(condition, gc)
		testutil.FailErr(t, condition, err)
		if got != want {
			t.Errorf("%s = %v, want %v", condition, got, want)
		}
	}
	for _, condition := range []string{`mcp_field_int("ratio") == 3`, `mcp_field_int("label") == 3`, `mcp_field_bool("count")`} {
		if _, err := EvaluateCondition(condition, gc); err == nil {
			t.Errorf("%s read a member of another type", condition)
		}
	}
}

// A rule needs the schema step exactly when it reads a value the step
// produces: an MCP profile fact whose published value follows the schema
// result, or an MCP profile function.
func TestMCPSchemaNeedFollowsSchemaOutputs(t *testing.T) {
	without := mustActivation(t, NewGuardContext())
	schemaGC := NewGuardContext()
	schemaGC.MCP.MCPSchemaMatched = true
	schemaGC.MCP.MCPFields = map[string]any{"k": true}
	with := mustActivation(t, schemaGC)
	mcp := oarcore.StandardProfiles()[oarcopy.ProfileMCP]
	for name := range mcp.Facts {
		reads := !reflect.DeepEqual(without[name], with[name])
		if got := rulesNeedMCPSchema([]*Rule{{When: name + " == " + name}}); got != reads {
			t.Errorf("rule reading %s needs schema = %v, its value follows the schema = %v", name, got, reads)
		}
	}
	for name := range mcp.Functions {
		if !rulesNeedMCPSchema([]*Rule{{When: name + `("k") == ` + name + `("k")`}}) {
			t.Errorf("rule calling %s does not apply the schema it reads", name)
		}
	}
}
