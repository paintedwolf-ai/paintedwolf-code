package oar

import (
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/mcp/bindings"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
)

func TestMCPProfileActivationProjection(t *testing.T) {
	t.Parallel()
	mcp := oarcore.StandardProfiles()[oarcopy.ProfileMCP]
	if len(mcp.Facts) == 0 {
		t.Fatal("standard MCP profile declares no facts")
	}

	zero := mustActivation(t, NewGuardContext())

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
	raw := mustActivation(t, gc)
	if raw["mcp_call_ok"] != true || raw["mcp_schema_matched"] != false {
		t.Fatal("provider success must not imply a matched schema")
	}
	matched, fields, err := bindings.Apply(extpackstest.MCPBindings(t), gc.MCP.MCPServerID, gc.MCP.MCPToolName, gc.MCP.MCPResultText)
	testutil.FailErr(t, "apply MCP binding", err)
	if !matched || fields["issue_id"] != "ISSUE-1" {
		t.Fatalf("echo schema did not bind: %v", fields)
	}
	gc.MCP.MCPSchemaMatched, gc.MCP.MCPFields = matched, fields
	populated := mustActivation(t, gc)
	want := map[string]any{
		"mcp_server_id": "fixture", "mcp_tool_name": "echo", "mcp_qualified_tool": tool,
		"mcp_configured_servers": []string{"fixture", "other"}, "mcp_enabled_servers": []string{"fixture"},
		"mcp_server_configured": true, "mcp_server_enabled": true, "mcp_call_ok": true,
		"mcp_error_code": "", "mcp_schema_matched": true, "mcp_result": map[string]any(fields),
	}
	for name, wantType := range mcp.Facts {
		zVal, ok := zero[name]
		if !ok {
			t.Errorf("zero activation missing standard MCP fact %q", name)
		} else if !wantType.AcceptsGoValue(zVal) {
			t.Errorf("zero activation fact %q has type %T, want %s", name, zVal, wantType)
		}

		pVal, ok := populated[name]
		if !ok {
			t.Errorf("populated activation missing standard MCP fact %q", name)
			continue
		}
		if !wantType.AcceptsGoValue(pVal) {
			t.Errorf("populated activation fact %q has type %T, want %s", name, pVal, wantType)
			continue
		}
		if _, ok := catalogueFacts[name]; !ok {
			t.Errorf("catalogue missing standard MCP fact %q", name)
		}
		if expected, ok := want[name]; !ok || !reflect.DeepEqual(pVal, expected) {
			t.Errorf("activation %q = %#v, want %#v", name, pVal, expected)
		}
	}

	// Protocol failure and server availability vary independently.
	ObserveMCPStructuralPost(gc, tool, cat, false, "MCP_TOOL_FAILED", "")
	enabledFailure := mustActivation(t, gc)
	if enabledFailure["mcp_server_enabled"] != true || enabledFailure["mcp_call_ok"] != false ||
		enabledFailure["mcp_schema_matched"] != false || enabledFailure["mcp_error_code"] != "MCP_TOOL_FAILED" ||
		!reflect.DeepEqual(enabledFailure["mcp_result"], map[string]any{}) {
		t.Fatal("enabled server failure changed availability or retained success")
	}

	cat.enabled = map[string]bool{"other": true}
	ObserveMCPStructuralPost(gc, tool, cat, false, "MCP_TOOL_FAILED", "")
	failed := mustActivation(t, gc)
	want["mcp_server_enabled"], want["mcp_enabled_servers"] = false, []string{"other"}
	want["mcp_call_ok"], want["mcp_error_code"] = false, "MCP_TOOL_FAILED"
	want["mcp_schema_matched"], want["mcp_result"] = false, map[string]any{}
	for name, expected := range want {
		if !reflect.DeepEqual(failed[name], expected) {
			t.Errorf("failed call %q = %#v, want %#v", name, failed[name], expected)
		}
	}
	ObserveMCPStructuralPre(gc, tool, cat)
	pre := mustActivation(t, gc)
	if pre["mcp_error_code"] != "" || pre["mcp_call_ok"] != false || pre["mcp_server_configured"] != true {
		t.Error("fresh observation retained a prior result or lost server configuration")
	}

	delete(cat.tools, tool)
	delete(cat.configured, "fixture")
	ObserveMCPStructuralPre(gc, tool, cat)
	removed := mustActivation(t, gc)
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

	// Verify the real publisher rejects an undeclared MCP fact key.
	installed, err := InstalledEngineDeclaration().HostBindingSet()
	testutil.FailErr(t, "HostBindingSet", err)
	pub, err := installed.NewContextFreePublisher(gc.SessionRole(), gc)
	testutil.FailErr(t, "NewContextFreePublisher", err)
	sp, err := pub.forSource(MCPSourceSymbol)
	testutil.FailErr(t, "forSource", err)
	undeclared := NewProfileFactKey[string]("mcp_undeclared_fact", oarcore.TypeString, oarcopy.ProfileMCP)
	if err := PublishFact(sp, undeclared, "unexpected"); err == nil {
		t.Fatal("expected publisher to reject undeclared MCP fact")
	}

	mistyped := NewProfileFactKey[bool]("mcp_server_id", oarcore.TypeBool, oarcopy.ProfileMCP)
	if err := PublishFact(sp, mistyped, true); err == nil {
		t.Fatal("publisher accepted a boolean for a string MCP fact")
	}

	// Condition coverage for all catalogued MCP facts and functions is enforced by
	// TestFactCatalogueMatchesConditionEnvironment; keep map-member access coverage here.
	if err := checkWhenAgainstSpec(`mcp_result.k == ""`, nil); err != nil {
		t.Fatalf("condition accessor mcp_result.k: %v", err)
	}
}

func TestMCPCatalogueNoVendorPrefixes(t *testing.T) {
	t.Parallel()
	for name := range catalogueFacts {
		for _, prefix := range []string{"linear_", "github_", "slack_"} {
			if strings.HasPrefix(name, prefix) {
				t.Fatalf("vendor-prefixed catalogue fact %q", name)
			}
		}
	}
}
