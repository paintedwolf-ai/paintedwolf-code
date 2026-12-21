package contract

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/terminal"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
)

func TestCwdRefusalPoliciesMatchRealProducers(t *testing.T) {
	ctx := t.Context()
	schemaDir := configlayout.SchemasDir(configlayout.FindModuleRoot())
	contractcheck.FailErr(t, "install anchor catalog", anchorcatalog.InstallBundled())
	contractcheck.FailErr(t, "install OAR engine declaration", oar.InstallEngineDeclarationBundled(schemaDir))

	catalog, err := extpacks.CatalogForConsumers()
	contractcheck.FailErr(t, "resolve effective pack catalog", err)
	loader, err := oar.NewLoader(schemaDir)
	contractcheck.FailErr(t, "new OAR loader", err)
	loader.SetDetectors(oar.HostDetectors(nil))
	rs, err := loader.LoadEffectivePolicyWithCatalog(catalog)
	contractcheck.FailErr(t, "load effective OAR policy", err)

	pipeline := oar.NewGuardPipeline(rs, loader, oar.NewCounterStore())
	pipeline.SetDetectors(oar.HostDetectors(nil))
	pipeline.EnableAnchor(oar.AnchorToolRejected)

	evaluateReject := func(t *testing.T, toolName string, args map[string]any, err error, wantCode, wantCWD string) {
		t.Helper()
		rej := toolrejection.AsToolReject(err)
		if rej == nil {
			t.Fatalf("%s error = %v, want *toolrejection.ToolReject", toolName, err)
		}
		if rej.Code.String() != wantCode {
			t.Fatalf("%s rejection code = %q, want %q (data=%+v)", toolName, rej.Code, wantCode, rej.Data)
		}
		rawCWD, present := rej.Data["cwd"]
		if !present {
			t.Fatalf("%s %s missing cwd key in rejection data: %+v", toolName, wantCode, rej.Data)
		}
		cwdStr, ok := rawCWD.(string)
		if !ok || cwdStr != wantCWD {
			t.Fatalf("%s %s cwd = %#v, want %q", toolName, wantCode, rawCWD, wantCWD)
		}

		gc := oar.NewGuardContext()
		gc.ObserveToolCall(toolName, args)
		gc.DeriveToolClassFacts()
		gc.ObservedRejectCode = rej.Code
		gc.PutRejectData(rej.Code.String(), rej.Data)

		res, evalErr := pipeline.EvaluateBlock(ctx, oar.AnchorToolRejected, gc)
		contractcheck.FailErr(t, "evaluate OAR policy for "+toolName+" "+wantCode, evalErr)
		if res.Decision == nil {
			t.Fatalf("%s %s produced no OAR decision", toolName, wantCode)
		}
		if res.Decision.Code.String() != wantCode {
			t.Errorf("%s OAR decision code = %q, want %q", toolName, res.Decision.Code, wantCode)
		}
		if gc.Invocation.Tool != toolName {
			t.Errorf("OAR invocation tool = %q, want %q", gc.Invocation.Tool, toolName)
		}
		if wantPy := toolName == "python"; gc.Invocation.ToolIsPython != wantPy {
			t.Errorf("%s ToolIsPython = %t, want %t", toolName, gc.Invocation.ToolIsPython, wantPy)
		}
	}

	cases := []struct {
		name     string
		cwdInput string
		wantCode string
	}{
		{name: "out_of_scope", cwdInput: "/etc", wantCode: "CWD_OUT_OF_SCOPE"},
		{name: "not_directory", cwdInput: "README.md", wantCode: "CWD_NOT_DIRECTORY"},
	}

	// command route via real CommandTool.Run
	cmdFixture := programtest.New(t, programtest.Options{Tools: []string{"command"}})
	contractcheck.FailErr(t, "write command README.md", os.WriteFile(filepath.Join(cmdFixture.Dir, "README.md"), []byte("ok\n"), 0o644))
	cmdTool := &command.CommandTool{Runner: hostcmd.NewRunner(), Boundary: cmdFixture.Boundary, Programs: cmdFixture.Runtime}
	for _, tc := range cases {
		t.Run("command/"+tc.name, func(t *testing.T) {
			args := map[string]any{"command": "pwd", "cwd": tc.cwdInput}
			_, runErr := cmdFixture.Invoke(t, ctx, "command", args, cmdTool.Run)
			evaluateReject(t, "command", args, runErr, tc.wantCode, tc.cwdInput)
		})
	}

	// verify route via real VerifyTool.Run
	verifyFixture := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	contractcheck.FailErr(t, "write verify README.md", os.WriteFile(filepath.Join(verifyFixture.Dir, "README.md"), []byte("ok\n"), 0o644))
	verifyTool := &native.VerifyTool{Programs: verifyFixture.Runtime}
	for _, tc := range cases {
		t.Run("verify/"+tc.name, func(t *testing.T) {
			args := map[string]any{"command": "pwd", "cwd": tc.cwdInput}
			_, runErr := verifyFixture.Invoke(t, ctx, "verify", args, verifyTool.Run)
			evaluateReject(t, "verify", args, runErr, tc.wantCode, tc.cwdInput)
		})
	}

	// terminal_open route via real terminal.OpenHandler
	termDir := t.TempDir()
	contractcheck.FailErr(t, "write terminal README.md", os.WriteFile(filepath.Join(termDir, "README.md"), []byte("ok\n"), 0o644))
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	termHandler := terminal.OpenHandler(bg)
	termCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-term", Agent: "implement"},
		Source: tools.InvocationSource{
			ActiveRootID: "r1",
			Roots: []projectroot.RootRef{
				{ID: "r1", Label: "repo", Variable: "repo", Path: termDir, IsPrimary: true},
			},
		},
	}
	for _, tc := range cases {
		t.Run("terminal_open/"+tc.name, func(t *testing.T) {
			args := map[string]any{"command": "/bin/sh", "cwd": tc.cwdInput}
			_, runErr := termHandler(ctx, args, termCtx)
			evaluateReject(t, "terminal_open", args, runErr, tc.wantCode, tc.cwdInput)
		})
	}

	// python route via real registered python tool handler in toolhost.Runtime
	pyDir := t.TempDir()
	contractcheck.FailErr(t, "write python README.md", os.WriteFile(filepath.Join(pyDir, "README.md"), []byte("ok\n"), 0o644))
	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		ConfigRoot:     configlayout.FindModuleRoot(),
		Catalog:        catalog,
		PortablePython: &portablepython.Service{},
	})
	contractcheck.FailErr(t, "new toolhost runtime", err)
	pyCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-py", Agent: "implement"},
		Source: tools.InvocationSource{
			ActiveRootID: "r1",
			Roots: []projectroot.RootRef{
				{ID: "r1", Label: "repo", Variable: "repo", Path: pyDir, IsPrimary: true},
			},
		},
	}
	for _, tc := range cases {
		t.Run("python/"+tc.name, func(t *testing.T) {
			args := map[string]any{"code": "pass", "cwd": tc.cwdInput}
			_, runErr := rt.Registry.Run(ctx, "python", args, pyCtx)
			evaluateReject(t, "python", args, runErr, tc.wantCode, tc.cwdInput)
		})
	}

	// Unlisted tool must not match either cwd policy selector.
	for _, code := range []string{"CWD_OUT_OF_SCOPE", "CWD_NOT_DIRECTORY"} {
		gc := oar.NewGuardContext()
		gc.ObserveToolCall("read", map[string]any{"path": "README.md"})
		gc.DeriveToolClassFacts()
		gc.ObservedRejectCode = policycodetest.Resolve(t, code)
		gc.PutRejectData(code, map[string]any{"cwd": "/etc"})
		res, evalErr := pipeline.EvaluateBlock(ctx, oar.AnchorToolRejected, gc)
		contractcheck.FailErr(t, "evaluate unlisted tool "+code, evalErr)
		if res.Decision != nil {
			t.Errorf("unlisted tool read unexpectedly matched %s: %+v", code, res.Decision)
		}
	}
}
