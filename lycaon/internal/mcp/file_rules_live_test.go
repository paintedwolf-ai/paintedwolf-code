package mcp

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	execpkg "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func newLiveStdioMCPRuntime(t *testing.T, projectRoot string) *Runtime {
	t.Helper()
	admissiontest.Require(t)
	_, err := confine.StartEgressBroker(t.TempDir(), net.Listen)
	testutil.FailErr(t, "start MCP egress broker", err)
	t.Cleanup(func() { _ = confine.StopEgressBroker() })

	bin := buildFakeStdioServer(t)
	body := fmt.Sprintf("providers:\n  - id: files\n    command: %q\n    args: []\n    enabled: true\n", bin)
	configtest.Overlay(t, map[config.Rel]string{config.DistroMCP: body})

	stateDir := t.TempDir()
	reg, err := NewRuntime(RuntimeOptions{
		StatePath: stateDir,
		Connector: SDKConnector{},
	})
	testutil.FailErr(t, "NewRuntime", err)
	t.Cleanup(func() { _ = reg.Connections.Close() })
	reg.Connections.SetDeviceProbeRoots(func() []string { return []string{projectRoot} })
	testutil.FailErr(t, "Catalog.Load", reg.Catalog.Load(context.Background()))
	testutil.FailErr(t, "SyncTools", reg.Tools.SyncTools(context.Background()))
	return reg
}

func testProjectRoot(t *testing.T) (root, secretFile, publicFile string) {
	t.Helper()
	raw := t.TempDir()
	resolved, err := filepath.EvalSymlinks(raw)
	testutil.FailErr(t, "resolve temp project root", err)
	secretDir := filepath.Join(resolved, "secrets")
	testutil.FailErr(t, "mkdir secrets", os.MkdirAll(secretDir, 0o700))
	secretFile = filepath.Join(secretDir, "secret.txt")
	publicFile = filepath.Join(resolved, "public.txt")
	testutil.FailErr(t, "write secret", os.WriteFile(secretFile, []byte("top-secret"), 0o600))
	testutil.FailErr(t, "write public", os.WriteFile(publicFile, []byte("hello"), 0o600))
	return resolved, secretFile, publicFile
}

func toolContextForProject(projectRoot string) tools.ToolContext {
	var tc tools.ToolContext
	tc.Identity.ProjectID = "proj-file-rules"
	tc.Source.Roots = []projectroot.RootRef{{
		ID:        "root-1",
		Path:      projectRoot,
		IsPrimary: true,
	}}
	return tc
}

func TestStdioMCPKeepsUserPathRules(t *testing.T) {
	projectRoot, secretFile, publicFile := testProjectRoot(t)
	reg := newLiveStdioMCPRuntime(t, projectRoot)

	tctx := toolContextForProject(projectRoot)
	tctx.Files.PathRules = pathrule.For("secrets/**", tctx.RuleFolders())

	// Control: cat under the shared confinement request is held by secrets/**.
	catBin, err := exec.LookPath("cat")
	testutil.FailErr(t, "locate cat", err)
	req := hitl.ActionConfineRequest(tools.ActionConfineInputsForContext(tctx, nil))
	req.Egress = confine.EgressDeny
	box, ok := confine.DefaultConfinement(req)
	if !ok || box == nil {
		t.Fatal("expected confinement for control cat command")
	}
	launch := execpkg.AgentLaunch(execpkg.LaunchAgentCommand, "control-cat", box)
	launch.PathAuthority = confine.NativeLaunchPaths(projectRoot)
	cmd, cleanup, err := execpkg.PrepareCommand(t.Context(), catBin, []string{secretFile}, execpkg.ExecOpts{
		Launch: launch,
		Env:    []string{"PATH=" + os.Getenv("PATH")},
	})
	testutil.FailErr(t, "prepare control cat", err)
	var catOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &catOut, &catOut
	catErr := execpkg.RunPrepared(t.Context(), cmd)
	cleanup()
	if catErr == nil || strings.Contains(catOut.String(), "top-secret") {
		t.Fatalf("control cat was not held by secrets/**: err=%v out=%q", catErr, catOut.String())
	}

	// Real stdio MCP server must keep the same path rule.
	scope := ScopeFromToolContext(tctx)
	gotPublic, err := reg.Calls.CallTool(t.Context(), scope, "files", "read_file", map[string]any{"path": publicFile})
	testutil.FailErr(t, "read public file via MCP", err)
	if strings.TrimSpace(gotPublic) != "hello" {
		t.Fatalf("public file = %q, want hello", gotPublic)
	}

	gotSecret, err := reg.Calls.CallTool(t.Context(), scope, "files", "read_file", map[string]any{"path": secretFile})
	if err == nil || strings.Contains(gotSecret, "top-secret") {
		t.Fatalf("MCP server read closed secret file: err=%v out=%q", err, gotSecret)
	}

	allowedWrite := filepath.Join(projectRoot, "allowed.txt")
	_, err = reg.Calls.CallTool(t.Context(), scope, "files", "write_file", map[string]any{"path": allowedWrite, "content": "ok"})
	testutil.FailErr(t, "write allowed file via MCP", err)
	if data, readErr := os.ReadFile(allowedWrite); readErr != nil || string(data) != "ok" {
		t.Fatalf("allowed write = %q err=%v", data, readErr)
	}

	closedWrite := filepath.Join(projectRoot, "secrets", "new.txt")
	if out, writeErr := reg.Calls.CallTool(t.Context(), scope, "files", "write_file", map[string]any{"path": closedWrite, "content": "leaked"}); writeErr == nil {
		t.Fatalf("MCP server wrote inside closed secrets/**: out=%q", out)
	}
	if _, statErr := os.Stat(closedWrite); !os.IsNotExist(statErr) {
		t.Fatalf("closed secret write created file: statErr=%v", statErr)
	}
}

func TestStdioMCPKeepsProjectChangeRules(t *testing.T) {
	projectRoot, _, publicFile := testProjectRoot(t)
	reg := newLiveStdioMCPRuntime(t, projectRoot)

	tctx := toolContextForProject(projectRoot)
	tctx.Files.ChangeRule = &tools.ProjectChangeRule{
		Rule: pathrule.Rule{Named: "project-readonly", Message: "project changes closed"},
	}
	tctx.Files.PathRules = tctx.Files.ChangeRule.ClosedFolders(tctx)

	scope := ScopeFromToolContext(tctx)
	gotPublic, err := reg.Calls.CallTool(t.Context(), scope, "files", "read_file", map[string]any{"path": publicFile})
	testutil.FailErr(t, "read public file under project change rule", err)
	if strings.TrimSpace(gotPublic) != "hello" {
		t.Fatalf("public file = %q, want hello", gotPublic)
	}

	blockedWrite := filepath.Join(projectRoot, "blocked.txt")
	if out, writeErr := reg.Calls.CallTool(t.Context(), scope, "files", "write_file", map[string]any{"path": blockedWrite, "content": "nope"}); writeErr == nil {
		t.Fatalf("MCP server wrote under project change rule: out=%q", out)
	}
	if _, statErr := os.Stat(blockedWrite); !os.IsNotExist(statErr) {
		t.Fatalf("project change rule write created file: statErr=%v", statErr)
	}
}

func TestStdioMCPRestartsWhenFileRulesChange(t *testing.T) {
	projectRoot, secretFile, _ := testProjectRoot(t)
	reg := newLiveStdioMCPRuntime(t, projectRoot)

	// Start with no path rules: server can read secret.txt.
	openCtx := toolContextForProject(projectRoot)
	openScope := ScopeFromToolContext(openCtx)
	pid1, err := reg.Calls.CallTool(t.Context(), openScope, "files", "pid", nil)
	testutil.FailErr(t, "first pid", err)
	gotBefore, err := reg.Calls.CallTool(t.Context(), openScope, "files", "read_file", map[string]any{"path": secretFile})
	testutil.FailErr(t, "read secret before rule added", err)
	if strings.TrimSpace(gotBefore) != "top-secret" {
		t.Fatalf("before rule = %q, want top-secret", gotBefore)
	}

	// Add a path rule closing secrets/**: next call must start a fresh server and hold secrets/**.
	closedCtx := toolContextForProject(projectRoot)
	closedCtx.Files.PathRules = pathrule.For("secrets/**", closedCtx.RuleFolders())
	closedScope := ScopeFromToolContext(closedCtx)

	pid2, err := reg.Calls.CallTool(t.Context(), closedScope, "files", "pid", nil)
	testutil.FailErr(t, "second pid", err)
	if strings.TrimSpace(pid2) == strings.TrimSpace(pid1) {
		t.Fatalf("MCP server did not restart after path rules changed: pid stayed %s", strings.TrimSpace(pid1))
	}
	gotAfter, err := reg.Calls.CallTool(t.Context(), closedScope, "files", "read_file", map[string]any{"path": secretFile})
	if err == nil || strings.Contains(gotAfter, "top-secret") {
		t.Fatalf("MCP server still read secret after rule change: err=%v out=%q", err, gotAfter)
	}
}

func TestStdioMCPAskRuleHoldsUnapprovedAndOpensApproved(t *testing.T) {
	projectRoot, secretFile, _ := testProjectRoot(t)
	otherSecret := filepath.Join(projectRoot, "secrets", "other.txt")
	testutil.FailErr(t, "write other secret", os.WriteFile(otherSecret, []byte("other-secret"), 0o600))
	reg := newLiveStdioMCPRuntime(t, projectRoot)

	tctx := toolContextForProject(projectRoot)
	rules := pathrule.For("secrets/**", tctx.RuleFolders())
	for i := range rules {
		rules[i].Asks = true
	}
	tctx.Files.PathRules = rules

	// Unapproved ask rule holds the path closed.
	unapprovedScope := ScopeFromToolContext(tctx)
	pid1, err := reg.Calls.CallTool(t.Context(), unapprovedScope, "files", "pid", nil)
	testutil.FailErr(t, "pid under unapproved ask rule", err)
	if out, readErr := reg.Calls.CallTool(t.Context(), unapprovedScope, "files", "read_file", map[string]any{"path": secretFile}); readErr == nil || strings.Contains(out, "top-secret") {
		t.Fatalf("unapproved ask rule let MCP server read secret: err=%v out=%q", readErr, out)
	}

	// Once a standing grant answers the ask rule for secretFile, the server restarts
	// and can read secretFile while other.txt stays closed.
	approvedCtx := tctx
	approvedCtx.Files.PathGrants = []pathgrant.Path{{
		Path:   secretFile,
		Access: pathgrant.AccessRead,
		Rules:  []string{rules[0].Key()},
	}}
	approvedScope := ScopeFromToolContext(approvedCtx)
	pid2, err := reg.Calls.CallTool(t.Context(), approvedScope, "files", "pid", nil)
	testutil.FailErr(t, "pid under approved ask rule", err)
	if strings.TrimSpace(pid2) == strings.TrimSpace(pid1) {
		t.Fatalf("MCP server did not restart after path grant opened ask rule: pid stayed %s", strings.TrimSpace(pid1))
	}
	gotSecret, err := reg.Calls.CallTool(t.Context(), approvedScope, "files", "read_file", map[string]any{"path": secretFile})
	testutil.FailErr(t, "read approved secret via MCP", err)
	if strings.TrimSpace(gotSecret) != "top-secret" {
		t.Fatalf("approved secret = %q, want top-secret", gotSecret)
	}
	if out, readErr := reg.Calls.CallTool(t.Context(), approvedScope, "files", "read_file", map[string]any{"path": otherSecret}); readErr == nil || strings.Contains(out, "other-secret") {
		t.Fatalf("unrelated secret opened by single-file grant: err=%v out=%q", readErr, out)
	}
}

func TestStdioMCPHostScopeUsesPathRulesSource(t *testing.T) {
	projectRoot, secretFile, publicFile := testProjectRoot(t)
	reg := newLiveStdioMCPRuntime(t, projectRoot)

	tctx := toolContextForProject(projectRoot)
	reg.Connections.SetPathRulesSource(func(context.Context, hitl.ActionScope) []pathrule.Rule {
		return pathrule.For("secrets/**", tctx.RuleFolders())
	})

	scope := ProjectScope("proj-host-scope", projectRoot, []string{projectRoot})
	gotPublic, err := reg.Calls.CallTool(t.Context(), scope, "files", "read_file", map[string]any{"path": publicFile})
	testutil.FailErr(t, "read public file under host scope", err)
	if strings.TrimSpace(gotPublic) != "hello" {
		t.Fatalf("public file = %q, want hello", gotPublic)
	}
	if out, readErr := reg.Calls.CallTool(t.Context(), scope, "files", "read_file", map[string]any{"path": secretFile}); readErr == nil || strings.Contains(out, "top-secret") {
		t.Fatalf("host-scoped MCP server read closed secret: err=%v out=%q", readErr, out)
	}
}
