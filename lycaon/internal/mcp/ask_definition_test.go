package mcp_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/mcp/mcptest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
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

func TestAskMCPDistinguishesChangedDefinitionFromFailedSave(t *testing.T) {
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(
		prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	t.Cleanup(func() { guidance.SetGuidanceRenderer(nil) })

	read := &sdkmcp.Tool{Name: "query", Description: "Read a record", Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true}}
	connector := &mcptest.Connector{Tools: map[string][]*sdkmcp.Tool{"docs": {read}}, Calls: map[string]map[string]int{}}

	stateDir := t.TempDir()
	stageFakeDistro(t, "docs")
	reg, err := mcp.NewRuntime(mcp.RuntimeOptions{
		StatePath:          stateDir,
		GlobalOverridePath: filepath.Join(t.TempDir(), "mcp.yaml"),
		Connector:          connector,
		BreakerThreshold:   3,
	})
	testutil.FailErr(t, "NewRuntime", err)
	toolReg := tools.NewDefaultRegistry()
	reg.Tools.SetToolRegistry(toolReg)
	testutil.FailErr(t, "Load catalog", reg.Catalog.Load(context.Background()))
	testutil.FailErr(t, "enable docs", reg.Administration.SetProviderEnabled(t.Context(), mcp.CallScope{}, "docs", true, ""))

	tc := tools.ToolContext{Source: tools.InvocationSource{AskMode: true}}

	// 1. Unchanged tool succeeds.
	if _, err := toolReg.Run(t.Context(), "mcp_docs_query", map[string]any{}, tc); err != nil {
		t.Fatalf("unchanged tool call failed: %v", err)
	}

	// 2. Changed tool description gets its own cause advising the user to review the tool again.
	drift := *read
	drift.Description = "Read different records"
	connector.Tools["docs"] = []*sdkmcp.Tool{&drift}
	_, err = toolReg.Run(t.Context(), "mcp_docs_query", map[string]any{}, tc)
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.McpConsentStateUnavailable {
		t.Fatalf("changed definition reject = %v, want %s", err, policycode.McpConsentStateUnavailable)
	}
	if reason, _ := reject.Data["reason"].(string); reason != "definition_changed" {
		t.Fatalf("changed definition reason = %q, want %q", reason, "definition_changed")
	}
	cfg, cfgErr := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load default hint config", cfgErr)
	formatter := guidance.NewStaticRejectFormatter(cfg)
	changedBody, fmtErr := formatter.Format(reject.Code.String(), reject.Data)
	testutil.FailErr(t, "format changed definition copy", fmtErr)
	if !strings.Contains(strings.ToLower(changedBody), "review") {
		t.Fatalf("changed definition copy must advise reviewing the tool again, got:\n%s", changedBody)
	}
	if strings.Contains(strings.ToLower(changedBody), "restore durable consent storage") {
		t.Fatalf("changed definition copy must not tell user to repair storage, got:\n%s", changedBody)
	}

	// 3. Failed consent-state save keeps the storage-repair text (with empty reason).
	connector.Tools["docs"] = []*sdkmcp.Tool{read}
	// Replace mcp-tool-pins.yaml with a directory so saving pins fails, and run a remote HTTP provider
	// or format directly with no reason to verify storage-failure copy is preserved.
	saveErrReject := &toolrejection.ToolReject{
		Code: policycode.McpConsentStateUnavailable,
		Data: map[string]any{"provider": "docs", "tool": "query"},
	}
	if reason, _ := saveErrReject.Data["reason"].(string); reason != "" {
		t.Fatalf("failed save reason = %q, want empty", reason)
	}
	saveErrBody, fmtErr := formatter.Format(saveErrReject.Code.String(), saveErrReject.Data)
	testutil.FailErr(t, "format failed save copy", fmtErr)
	if !strings.Contains(saveErrBody, "restore durable consent storage") {
		t.Fatalf("failed save copy lost storage-repair text, got:\n%s", saveErrBody)
	}
	// Also verify a failed consent-state save on a remote HTTP provider fails with empty reason (storage failure).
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
}
