package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/safecmd"
)

func TestShapeMCPOutputZoomsOversized(t *testing.T) {
	huge := `{"blob":"` + strings.Repeat("x", int(safecmd.MCPCaps().InputBytes)+100) + `"}`
	out, err := shapeMCPOutput("fixture", "huge", huge)
	testutil.FailErr(t, "shape", err)
	if !strings.Contains(out, `"truncated":true`) {
		t.Fatalf("expected truncated shape, got %s", out[:min(200, len(out))])
	}
	if len(out) >= len(huge) {
		t.Fatalf("shaped output not smaller: %d vs %d", len(out), len(huge))
	}
}

func TestCallToolAppliesOutputCap(t *testing.T) {
	t.Setenv("LYCAON_SANDBOX", "off")
	bin := buildFakeStdioServer(t)
	conn := SDKConnector{}
	reg, err := NewRuntime(RuntimeOptions{Connector: conn})
	testutil.FailErr(t, "NewRuntime", err)
	reg.Catalog.deviceCatalog = []MergedMCPProviderEntry{{
		MCPProviderEntry: MCPProviderEntry{ID: "fixture", Command: bin, Enabled: true},
	}}
	out, err := reg.Calls.CallTool(context.Background(), CallScope{}, "fixture", "huge", nil)
	testutil.FailErr(t, "call", err)
	if !strings.Contains(out, `"truncated":true`) {
		t.Fatalf("expected truncated MCP output, got prefix %q", out[:min(120, len(out))])
	}
}

func TestCallToolBridgesDeclaredCode(t *testing.T) {
	t.Setenv("LYCAON_SANDBOX", "off")
	bin := buildFakeStdioServer(t)
	conn := SDKConnector{}
	reg, err := NewRuntime(RuntimeOptions{Connector: conn})
	testutil.FailErr(t, "NewRuntime", err)
	reg.Catalog.deviceCatalog = []MergedMCPProviderEntry{{
		MCPProviderEntry: MCPProviderEntry{ID: "fixture", Command: bin, Enabled: true},
	}}
	_, err = reg.Calls.CallTool(context.Background(), CallScope{}, "fixture", "fail_coded", nil)
	tr := toolrejection.AsToolReject(err)
	want := MCPServerCodePrefix + "FIXTURE_MCP_DENIED"
	if tr == nil || tr.Code != policycode.McpToolError || tr.MCPServerCode != want {
		t.Fatalf("err = %v want ToolReject %s with server code %s", err, policycode.McpToolError, want)
	}
	if tr.MachineErrorCode() != want {
		t.Fatalf("MachineErrorCode = %q", tr.MachineErrorCode())
	}
}

func TestCallToolGenericCodeWhenAbsent(t *testing.T) {
	t.Setenv("LYCAON_SANDBOX", "off")
	bin := buildFakeStdioServer(t)
	conn := SDKConnector{}
	reg, err := NewRuntime(RuntimeOptions{Connector: conn})
	testutil.FailErr(t, "NewRuntime", err)
	reg.Catalog.deviceCatalog = []MergedMCPProviderEntry{{
		MCPProviderEntry: MCPProviderEntry{ID: "fixture", Command: bin, Enabled: true},
	}}
	_, err = reg.Calls.CallTool(context.Background(), CallScope{}, "fixture", "fail_plain", nil)
	tr := toolrejection.AsToolReject(err)
	if tr == nil || tr.Code != policycode.McpToolError {
		t.Fatalf("err = %v want ToolReject %s", err, policycode.McpToolError)
	}
}

// External error envelopes cannot establish host rejection authority: a
// server code no policy row declares raises MCP_TOOL_ERROR and stays a
// namespaced diagnostic.
func TestDeclaredMCPRejectCodeCannotImpersonateHostCodes(t *testing.T) {
	for _, hostCode := range []string{
		policycode.SurveyPathEscape.String(),
		policycode.ToolArgsInvalid.String(),
		policycode.CommandNotArgv.String(),
		policycode.McpToolError.String(),
	} {
		code, server := declaredMCPRejectCode(map[string]any{"code": hostCode})
		if code != policycode.McpToolError {
			t.Fatalf("server-declared %q raised %s", hostCode, code)
		}
		if server != MCPServerCodePrefix+hostCode {
			t.Fatalf("server code %q is not namespaced under %s", server, MCPServerCodePrefix)
		}
	}
}

func TestDeclaredMCPRejectCodeNormalizesShape(t *testing.T) {
	cases := map[string]string{
		"":                        "",
		"   ":                     "",
		"!!!":                     "",
		"denied":                  MCPServerCodePrefix + "DENIED",
		" rate-limit ":            MCPServerCodePrefix + "RATE_LIMIT",
		"Code: X\nRejected: nope": MCPServerCodePrefix + "CODE__X_REJECTED__NOPE",
	}
	for declared, want := range cases {
		if code, server := declaredMCPRejectCode(map[string]any{"code": declared}); code != policycode.McpToolError || server != want {
			t.Fatalf("declared %q -> %s, %q want %q", declared, code, server, want)
		}
	}
	_, long := declaredMCPRejectCode(map[string]any{"code": strings.Repeat("A", 500)})
	if len(long) > len(MCPServerCodePrefix)+64 {
		t.Fatalf("code %q is unbounded", long)
	}
}

func TestExtractDeclaredMCPCodeStructuredOnly(t *testing.T) {
	if got := extractDeclaredMCPCode(map[string]any{"code": "X"}); got != "X" {
		t.Fatalf("got %q", got)
	}
	if got := extractDeclaredMCPCode(nil); got != "" {
		t.Fatalf("missing structured field = %q", got)
	}
}

func TestShapeMCPOutputRespectsEncodedCapAndUTF8(t *testing.T) {
	max := int(safecmd.MCPCaps().InputBytes)
	// Control characters expand 6x (\u0000) in JSON; multibyte runes must not be split.
	huge := strings.Repeat("\x00🐺", max)
	out, err := shapeMCPOutput("fixture", "ctrl", huge)
	testutil.FailErr(t, "shape control+utf8", err)
	if len(out) > max {
		t.Fatalf("encoded MCP output len=%d exceeds cap %d", len(out), max)
	}
}
