package oar

import (
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMCPCatalogueContainsProfileFacts(t *testing.T) {
	t.Parallel()
	mcp := oarcore.StandardProfiles()[oarcopy.ProfileMCP]
	if len(mcp.Facts) == 0 {
		t.Fatal("standard MCP profile declares no facts")
	}
	for name := range mcp.Facts {
		if _, ok := catalogueFacts[name]; !ok {
			t.Fatalf("catalogueFacts missing standard MCP fact %q", name)
		}
	}
}

func TestMCPProfileActivationProjection(t *testing.T) {
	t.Parallel()
	mcp := oarcore.StandardProfiles()[oarcopy.ProfileMCP]
	if len(mcp.Facts) == 0 {
		t.Fatal("standard MCP profile declares no facts")
	}

	zero := mustActivation(t, NewGuardContext())

	cat := &fakeMCPCatalog{
		configured: map[string]bool{"fixture": true},
		enabled:    map[string]bool{"fixture": true},
		tools: map[string]struct{ providerID, toolName string }{
			"mcp_fixture_echo": {providerID: "fixture", toolName: "echo"},
		},
	}
	gc := NewGuardContext()
	ObserveMCPStructuralPost(gc, "mcp_fixture_echo", cat, true, "MCP_SAMPLE_ERR", `{"ok":true}`)
	gc.MCP.MCPSchemaMatched = true
	gc.MCP.MCPFields = map[string]any{"ok": true, "count": int64(3)}

	populated := mustActivation(t, gc)

	for name, wantType := range mcp.Facts {
		zVal, ok := zero[name]
		if !ok {
			t.Errorf("zero activation missing standard MCP fact %q", name)
		} else if !matchesGoType(wantType, zVal) {
			t.Errorf("zero activation fact %q has type %T, want %s", name, zVal, wantType)
		}

		pVal, ok := populated[name]
		if !ok {
			t.Errorf("populated activation missing standard MCP fact %q", name)
			continue
		}
		if !matchesGoType(wantType, pVal) {
			t.Errorf("populated activation fact %q has type %T, want %s", name, pVal, wantType)
			continue
		}
		if reflect.DeepEqual(pVal, zeroForFactType(wantType)) {
			t.Errorf("populated activation fact %q stayed at zero value %#v", name, pVal)
		}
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
	bindings, err := InstalledEngineDeclaration().HostBindingSet()
	testutil.FailErr(t, "HostBindingSet", err)
	pub, err := bindings.NewContextFreePublisher(gc.Session.Role, gc)
	testutil.FailErr(t, "NewContextFreePublisher", err)
	sp, err := pub.ForSource(MCPSourceSymbol)
	testutil.FailErr(t, "ForSource", err)
	undeclared := NewFactKey[string]("mcp_undeclared_fact", oarcore.TypeString)
	if err := PublishFact(sp, undeclared, "unexpected"); err == nil {
		t.Fatal("expected publisher to reject undeclared MCP fact")
	}

	if populated["mcp_server_id"] != "fixture" || populated["mcp_qualified_tool"] != "mcp_fixture_echo" {
		t.Errorf("MCP tool identity was not preserved: server=%v qualified=%v", populated["mcp_server_id"], populated["mcp_qualified_tool"])
	}
	mistyped := NewFactKey[bool]("mcp_server_id", oarcore.TypeBool)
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
