package mcp_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/mcp/mcptest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestAskMCPRechecksLiveDeclarationWithoutCallingChangedTool(t *testing.T) {
	read := &sdkmcp.Tool{Name: "query", Description: "Read a record", Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true}}
	write := &sdkmcp.Tool{Name: "put", Description: "Change a record"}
	connector := &mcptest.Connector{Tools: map[string][]*sdkmcp.Tool{"docs": {read, write}}, Calls: map[string]map[string]int{}}
	runtime := newTestRegistry(t, connector, "docs")
	registry := tools.NewDefaultRegistry()
	runtime.Tools.SetToolRegistry(registry)
	testutil.FailErr(t, "enable docs", runtime.Administration.SetProviderEnabled(t.Context(), mcp.CallScope{}, "docs", true, ""))
	tc := tools.ToolContext{Source: tools.InvocationSource{AskMode: true}}

	_, err := registry.Run(t.Context(), "mcp_docs_query", map[string]any{}, tc)
	testutil.FailErr(t, "read from connected tool", err)
	assertRefusal := func(name, want string) {
		t.Helper()
		_, err := registry.Run(t.Context(), name, map[string]any{}, tc)
		if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code.String() != want {
			t.Fatalf("%s reject = %v, want %s", name, err, want)
		}
	}
	assertRefusal("mcp_docs_put", policycode.SessionAskModeActive.String())
	drift := *read
	drift.Description = "Read different records"
	connector.Tools["docs"] = []*sdkmcp.Tool{&drift, write}
	assertRefusal("mcp_docs_query", policycode.McpConsentStateUnavailable.String())
	drift.Annotations = &sdkmcp.ToolAnnotations{ReadOnlyHint: false}
	assertRefusal("mcp_docs_query", policycode.SessionAskModeActive.String())
	if calls := connector.Calls["docs"]; calls["query"] != 1 || calls["put"] != 0 {
		t.Fatalf("provider received prohibited calls: %v", calls)
	}
}

func newAskTestRuntime(t *testing.T, read *sdkmcp.Tool) (*mcp.Runtime, *tools.DefaultRegistry, *mcptest.Connector) {
	t.Helper()
	connector := &mcptest.Connector{Tools: map[string][]*sdkmcp.Tool{"docs": {read}}, Calls: map[string]map[string]int{}}
	runtime := newTestRegistry(t, connector, "docs")
	registry := tools.NewDefaultRegistry()
	runtime.Tools.SetToolRegistry(registry)
	testutil.FailErr(t, "enable docs", runtime.Administration.SetProviderEnabled(t.Context(), mcp.CallScope{}, "docs", true, ""))
	return runtime, registry, connector
}

func TestAskMCPAllowsUnchangedToolDefinition(t *testing.T) {
	read := &sdkmcp.Tool{Name: "query", Description: "Read a record", Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true}}
	_, registry, connector := newAskTestRuntime(t, read)
	tc := tools.ToolContext{Source: tools.InvocationSource{AskMode: true}}

	if _, err := registry.Run(t.Context(), "mcp_docs_query", map[string]any{}, tc); err != nil {
		t.Fatalf("unchanged tool call failed: %v", err)
	}
	if got := connector.Calls["docs"]["query"]; got != 1 {
		t.Fatalf("provider query calls = %d, want 1", got)
	}
}

func TestAskMCPRejectsChangedToolDefinitionUntilResync(t *testing.T) {
	read := &sdkmcp.Tool{Name: "query", Description: "Read a record", Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true}}
	runtime, registry, connector := newAskTestRuntime(t, read)
	tc := tools.ToolContext{Source: tools.InvocationSource{AskMode: true}}

	drift := *read
	drift.Description = "Read different records"
	connector.Tools["docs"] = []*sdkmcp.Tool{&drift}

	_, err := registry.Run(t.Context(), "mcp_docs_query", map[string]any{}, tc)
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.McpConsentStateUnavailable {
		t.Fatalf("changed definition reject = %v, want %s", err, policycode.McpConsentStateUnavailable)
	}
	if reason, _ := reject.Data["reason"].(string); reason != "definition_changed" {
		t.Fatalf("changed definition reason = %q, want %q", reason, "definition_changed")
	}
	if got := connector.Calls["docs"]["query"]; got != 0 {
		t.Fatalf("changed tool invoked provider %d times before resync, want 0", got)
	}

	_, err = runtime.Administration.ResyncProvider(t.Context(), mcp.CallScope{}, "docs")
	testutil.FailErr(t, "resync docs", err)

	if _, err := registry.Run(t.Context(), "mcp_docs_query", map[string]any{}, tc); err != nil {
		t.Fatalf("same call after resync failed: %v", err)
	}
	if got := connector.Calls["docs"]["query"]; got != 1 {
		t.Fatalf("provider query calls after resync = %d, want 1", got)
	}
}

func TestAskMCPRejectsRemovedToolWithOwnReason(t *testing.T) {
	read := &sdkmcp.Tool{Name: "query", Description: "Read a record", Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true}}
	_, registry, connector := newAskTestRuntime(t, read)
	tc := tools.ToolContext{Source: tools.InvocationSource{AskMode: true}}

	connector.Tools["docs"] = nil

	_, err := registry.Run(t.Context(), "mcp_docs_query", map[string]any{}, tc)
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.McpConsentStateUnavailable {
		t.Fatalf("removed tool reject = %v, want %s", err, policycode.McpConsentStateUnavailable)
	}
	if reason, _ := reject.Data["reason"].(string); reason != "tool_removed" {
		t.Fatalf("removed tool reason = %q, want %q", reason, "tool_removed")
	}
	if got := connector.Calls["docs"]["query"]; got != 0 {
		t.Fatalf("removed tool invoked provider %d times, want 0", got)
	}
}

func TestAskMCPRejectsFailedConsentSaveWithEmptyReason(t *testing.T) {
	read := &sdkmcp.Tool{Name: "query", Description: "Read a record", Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true}}
	tc := tools.ToolContext{Source: tools.InvocationSource{AskMode: true}}

	badState := t.TempDir()
	pinPath := filepath.Join(badState, mcp.DefaultToolPinsPath)
	priorPins := "providers:\n  remote_docs:\n    query: prior-fingerprint\n"
	if wErr := os.WriteFile(pinPath, []byte(priorPins), 0o600); wErr != nil {
		t.Fatalf("write prior pins: %v", wErr)
	}
	remoteOverride := filepath.Join(t.TempDir(), "mcp.yaml")
	remoteYAML := "providers:\n  - id: remote_docs\n    enabled: true\n    url: https://mcp.example.com/rpc\n"
	if wErr := os.WriteFile(remoteOverride, []byte(remoteYAML), 0o600); wErr != nil {
		t.Fatalf("write remote override: %v", wErr)
	}
	remoteConn := &mcptest.Connector{Tools: map[string][]*sdkmcp.Tool{"remote_docs": {read}}, Calls: map[string]map[string]int{}}
	remoteReg, err := mcp.NewRuntime(mcp.RuntimeOptions{
		StatePath:          badState,
		GlobalOverridePath: remoteOverride,
		Connector:          remoteConn,
		BreakerThreshold:   3,
	})
	testutil.FailErr(t, "NewRuntime remote", err)
	remoteToolReg := tools.NewDefaultRegistry()
	remoteReg.Tools.SetToolRegistry(remoteToolReg)
	testutil.FailErr(t, "Load remote catalog", remoteReg.Catalog.Load(context.Background()))
	testutil.FailErr(t, "enable remote_docs", remoteReg.Administration.SetProviderEnabled(t.Context(), mcp.CallScope{}, "remote_docs", true, ""))
	_ = os.Remove(pinPath)
	if mkErr := os.Mkdir(pinPath, 0o750); mkErr != nil {
		t.Fatalf("mkdir pin path: %v", mkErr)
	}

	_, err = remoteToolReg.Run(t.Context(), "mcp_remote_docs_query", map[string]any{}, tc)
	if err == nil {
		t.Fatal("remote_docs call succeeded despite unreadable consent storage")
	}
	var toolRej *toolrejection.ToolReject
	if !errors.As(err, &toolRej) || toolRej.Code != policycode.McpConsentStateUnavailable {
		t.Fatalf("failed save reject = %v, want %s", err, policycode.McpConsentStateUnavailable)
	}
	if reason, _ := toolRej.Data["reason"].(string); reason != "" {
		t.Fatalf("failed save reject reason = %q, want empty", reason)
	}
	if got := remoteConn.Calls["remote_docs"]["query"]; got != 0 {
		t.Fatalf("failed save invoked provider %d times, want 0", got)
	}
}
