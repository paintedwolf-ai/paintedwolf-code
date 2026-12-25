package toolexecution

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

type capturePolicy struct {
	eval platform.PolicyContext
}

func (p *capturePolicy) Evaluate(_ context.Context, eval platform.PolicyContext) (*platform.PolicyDecision, error) {
	p.eval = eval
	return &platform.PolicyDecision{Allowed: true}, nil
}

func TestStructuredRegistryIdentityReachesProductionDetection(t *testing.T) {
	t.Parallel()
	registry := tools.NewDefaultRegistry()
	const tool = "mcp_payments_create_charge"
	testutil.FailErr(t, "register tool", registry.RegisterDefinition(tools.Definition{
		Contract: toolcontract.External("test"),
		Handler: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			return "ok", nil
		},
		Meta: tools.ToolMeta{
			Name: tool, Description: "charge", ArgsSchema: map[string]any{"type": "object"},
			ApprovalCategory: "mcp", ApprovalSubject: "payments.create_charge",
		},
	}))

	policy := &capturePolicy{}
	executor := NewExecutor(policy, registry, "implement")
	projectDir := t.TempDir()
	_, err := executor.Invoke(context.Background(), tool, map[string]any{
		"amount": 2500, "customer_id": "cus_123",
	}, tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Label: "root", Path: projectDir, IsPrimary: true}},
			ActiveRootID: "root"},
		Identity: tools.InvocationIdentity{SessionID: "session",
			ToolCallID: "action"},
	})
	testutil.FailErr(t, "Invoke", err)
	if policy.eval.ApprovalCategory != "mcp" || policy.eval.ApprovalSubject != "payments.create_charge" {
		t.Fatalf("policy identity=(%q,%q)", policy.eval.ApprovalCategory, policy.eval.ApprovalSubject)
	}

	catalog := loadShippedDetectionCatalog(t)
	semantics, err := detectionpack.LoadActionSemantics("")
	testutil.FailErr(t, "LoadActionSemantics", err)
	source := detectionpack.NewGateSource(detectionpack.NewMatcher(catalog), semantics)
	hit, ok := source.MatchAction(proposedActionFromPolicy(policy.eval), "balanced")
	if !ok || hit.PackID != "structured-action-outcomes" || hit.RuleTitle != "Execute a financial action" {
		t.Fatalf("structured detection=%+v ok=%v", hit, ok)
	}
}

func TestNativeTargetFilesReachProductionDetection(t *testing.T) {
	schemas := approvalCatalog(t)
	catalog := loadShippedDetectionCatalog(t)
	semantics, err := detectionpack.LoadActionSemantics("")
	testutil.FailErr(t, "LoadActionSemantics", err)
	source := detectionpack.NewGateSource(detectionpack.NewMatcher(catalog), semantics)

	cases := []struct {
		name  string
		tool  string
		args  map[string]any
		title string
	}{
		{"git restore", "git_restore", map[string]any{"paths": []string{"src/main.go"}}, "Discard local changes with Git restore"},
		{"ssh access", "write", map[string]any{"path": "~/.ssh/authorized_keys", "content": "fixture"}, "Change SSH authorized keys"},
		{"shell startup", "edit", map[string]any{"path": "~/.zshrc", "old_string": "before", "new_string": "after"}, "Change a shell startup file"},
		{"service definition", "write", map[string]any{"path": "~/Library/LaunchAgents/example.plist", "content": "fixture"}, "Change an automatic service definition"},
		{"security config", "edit", map[string]any{"path": "/etc/ssh/sshd_config", "old_string": "before", "new_string": "after"}, "Change a host access-control configuration"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			action := proposedActionFromPolicy(platform.PolicyContext{
				ToolName: tc.tool, PathArguments: schemas.Tools[tc.tool].PathArguments, ToolArgs: tc.args, ProjectDir: t.TempDir(),
				SessionID: "session", ActionID: "action",
			})
			if len(action.Invocation.Files) == 0 {
				t.Fatal("policy adapter projected no target files")
			}
			hit, ok := source.MatchAction(action, "balanced")
			if !ok || hit.PackID != "structured-action-outcomes" || hit.RuleTitle != tc.title {
				t.Fatalf("native detection=%+v ok=%v", hit, ok)
			}
		})
	}

	read := proposedActionFromPolicy(platform.PolicyContext{
		ToolName: "read", PathArguments: schemas.Tools["read"].PathArguments, ToolArgs: map[string]any{"path": "~/.ssh/authorized_keys"},
		ProjectDir: t.TempDir(), SessionID: "session", ActionID: "read-action",
	})
	if hit, ok := source.MatchAction(read, "light"); ok {
		t.Fatalf("read-only sensitive path matched %+v", hit)
	}
}

func loadShippedDetectionCatalog(t *testing.T) *detectionpack.Catalog {
	t.Helper()
	effective, err := extpacks.ResolveStockCatalog(t.Context(), nil)
	testutil.FailErr(t, "resolve shipped packs", err)
	packs, diagnostics := extpacks.LoadEffectiveDetectionPacks(effective)
	if len(diagnostics) != 0 {
		t.Fatalf("load shipped packs: %+v", diagnostics)
	}
	catalog, err := detectionpack.LoadCatalog(detectionpack.Input{Contributed: packs})
	testutil.FailErr(t, "load detection catalog", err)
	return catalog
}

func TestInspectionArgsFolderVariablesAndDetectionReach(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	apiDir := filepath.Join(base, "api")
	scratchDir := filepath.Join(base, "scratch")
	testutil.FailErr(t, "mkdir api", os.MkdirAll(apiDir, 0o755))
	testutil.FailErr(t, "mkdir scratch", os.MkdirAll(scratchDir, 0o755))

	b := &Boundary{}
	var baseTC tools.ToolContext
	baseTC.Source.Roots = []projectroot.RootRef{{ID: "r1", Label: "api", Variable: "api", Path: apiDir, IsPrimary: true}}
	baseTC.Source.ActiveRootID = "r1"
	baseTC.Host.SessionScratchDir = scratchDir

	writeRoots := []string{apiDir, scratchDir}

	// Pre-run readers see the words that run: a program expands folder
	// variables, a terminal and a capture run them as written. The executable
	// command source stays as it is.
	const written = `rm -rf "$api/build"`
	resolved := `rm -rf "` + apiDir + `/build"`
	for _, call := range []struct{ tool, capture, want string }{
		{"command", "", resolved},
		{"verify", "", resolved},
		{"command", tools.CommandTerminalCapture, written},
		{"command", tools.CommandSnapshotCapture, written},
		{"terminal_open", "", written},
	} {
		toolName, wantCmd := call.tool, call.want
		tc := baseTC
		orig := map[string]any{"command": written}
		if call.capture != "" {
			orig[call.capture] = map[string]any{}
		}
		execArgs, err := b.expandCommandOperands(t.Context(), toolName, "default", orig, &tc)
		testutil.FailErr(t, "expand "+toolName, err)
		if execArgs["command"] != orig["command"] {
			t.Fatalf("%s executable command mutated: got %q want %q", toolName, execArgs["command"], orig["command"])
		}
		inspectArgs := b.inspectionArgsForFolderVariables(t.Context(), toolName, execArgs, tc)
		if inspectArgs["command"] != wantCmd {
			t.Fatalf("%s inspection command = %q, want %q", toolName, inspectArgs["command"], wantCmd)
		}
	}

	// Pipeline array form is also resolved for pre-run readers.
	pipeOrig := map[string]any{"pipeline": []any{`cat "$api/go.mod"`, `wc -l`}}
	pipeInspect := b.inspectionArgsForFolderVariables(t.Context(), "command", pipeOrig, baseTC)
	gotPipe, ok := pipeInspect["pipeline"].([]any)
	if !ok || len(gotPipe) != 2 || gotPipe[0] != `cat "`+apiDir+`/go.mod"` || gotPipe[1] != "wc -l" {
		t.Fatalf("pipeline inspection = %#v", pipeInspect["pipeline"])
	}

	// Changed IFS preserves executable source untouched and leaves unquoted $api unproven.
	ifsOrig := map[string]any{"command": `IFS=/; echo $api`}
	ifsExec, err := b.expandCommandOperands(t.Context(), "command", "default", ifsOrig, &baseTC)
	testutil.FailErr(t, "expand IFS command", err)
	if ifsExec["command"] != ifsOrig["command"] {
		t.Fatalf("IFS command executable mutated: %q", ifsExec["command"])
	}
	ifsInspect := b.inspectionArgsForFolderVariables(t.Context(), "command", ifsExec, baseTC)
	if ifsInspect["command"] != ifsOrig["command"] {
		t.Fatalf("IFS unquoted command should not substitute: %q", ifsInspect["command"])
	}

	// Detection pack local vs unproven cases from acceptance-plan.md.
	localCmds := []string{
		`rm -rf "$scratch/tmp"`,
		`rm -rf "$api/build"`,
		`chmod 600 "$api/x"`,
		`git -C "$api" clean -fd`,
	}
	for _, cmd := range localCmds {
		inspectArgs := b.inspectionArgsForFolderVariables(t.Context(), "command", map[string]any{"command": cmd}, baseTC)
		reach := detectionpack.ResolveEffectReach("command", inspectArgs, apiDir, writeRoots)
		if reach != detectionpack.EffectReachLocal {
			t.Fatalf("command %q (inspection %q) EffectReach = %q, want %q", cmd, inspectArgs["command"], reach, detectionpack.EffectReachLocal)
		}
	}

	unprovenCmds := []string{
		`api=/; rm -rf "$api/build"`,
		`eval 'api=/'; rm -rf "$api/build"`,
	}
	for _, cmd := range unprovenCmds {
		inspectArgs := b.inspectionArgsForFolderVariables(t.Context(), "command", map[string]any{"command": cmd}, baseTC)
		if inspectArgs["command"] != cmd {
			t.Fatalf("expected written/eval command %q to remain unchanged, got %q", cmd, inspectArgs["command"])
		}
		reach := detectionpack.ResolveEffectReach("command", inspectArgs, apiDir, writeRoots)
		if reach == detectionpack.EffectReachLocal {
			t.Fatalf("command %q must not be proven local", cmd)
		}
	}
}
