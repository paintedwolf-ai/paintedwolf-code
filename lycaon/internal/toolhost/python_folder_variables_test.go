package toolhost

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestWorkerBranchParityAcrossSeededVarsCwdApprovalAndPythonScript(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	dashDir := filepath.Join(base, "dash")
	apiDir := filepath.Join(base, "api")
	branchRoot := filepath.Join(base, "worker-branch")
	testutil.FailErr(t, "mkdir dash", os.MkdirAll(dashDir, 0o755))
	testutil.FailErr(t, "mkdir api", os.MkdirAll(apiDir, 0o755))
	testutil.FailErr(t, "mkdir branch", os.MkdirAll(branchRoot, 0o755))

	outsideRoot := projectroot.RootRef{ID: "r-outside", Label: "outside", Outside: true}
	var workerTC tools.ToolContext
	workerTC.Source.Roots = []projectroot.RootRef{
		{ID: "r-dash", Label: "dash", Variable: "dash", Path: dashDir, IsPrimary: true},
		{ID: "r-api", Label: "api", Variable: "api", Path: apiDir},
		outsideRoot,
	}
	workerTC.Source.ActiveRootID = "r-dash"
	workerTC.Source.WorkerBranchRoot = branchRoot

	// 1. Seeded command variable, cwd approval path, and @api approval path all agree.
	seededVars := projectpaths.FolderVariables(workerTC)
	apiSeeded := seededVars["api"]
	if apiSeeded == "" {
		t.Fatalf("expected seeded api variable for worker, got %+v", seededVars)
	}
	if _, hasOutside := seededVars["outside"]; hasOutside {
		t.Fatalf("outside namespace must not appear in seeded vars: %+v", seededVars)
	}
	if _, err := tools.CallerRootDir(workerTC, outsideRoot); err == nil {
		t.Fatal("expected CallerRootDir to reject outside namespace")
	}

	cwdApproval, err := tools.ApprovalFolderVariablePath(workerTC, "$api")
	testutil.FailErr(t, "cwd approval $api", err)
	labelApproval, err := tools.ApprovalFilePath(workerTC, "@api")
	testutil.FailErr(t, "approval @api", err)
	if apiSeeded != cwdApproval || cwdApproval != labelApproval {
		t.Fatalf("worker root resolution diverged: seeded=%q cwd=%q label=%q", apiSeeded, cwdApproval, labelApproval)
	}

	// 2. Python script approval path matches the worker branch execution target.
	scriptApproval, err := tools.ApprovalFolderVariablePath(workerTC, "$api/tools/check.py")
	testutil.FailErr(t, "python script approval", err)
	roots, specs := buildPythonRoots(t.Context(), nil, workerTC, "command", false)
	var apiHostDir string
	for _, r := range roots {
		if r.ID == "r-outside" {
			t.Fatal("outside namespace must not be mounted in python roots")
		}
		if r.ID == "r-api" {
			apiHostDir = r.Dir
		}
	}
	if apiHostDir == "" {
		t.Fatal("expected r-api in python roots")
	}
	guestScript := pythonGuestScript(portablepython.ToolRequest{Script: scriptApproval, Roots: roots, RootSpecs: specs})
	if guestScript != "/workspace/@api/tools/check.py" {
		t.Fatalf("guestScript = %q, want /workspace/@api/tools/check.py", guestScript)
	}
	execTarget := filepath.Join(apiHostDir, "tools", "check.py")
	if scriptApproval != execTarget {
		t.Fatalf("worker python script approval=%q != execution target=%q", scriptApproval, execTarget)
	}
	if filepath.Dir(apiHostDir) != branchRoot {
		t.Fatalf("worker python root %q does not live under worker branch %q", apiHostDir, branchRoot)
	}
}

func TestPythonGuestScriptAddresses(t *testing.T) {
	t.Parallel()
	var tc tools.ToolContext
	base := t.TempDir()
	root := filepath.Join(base, "app")
	tc.Source.Roots = []projectroot.RootRef{
		{ID: "r1", Label: "My App", Variable: "my_app", Path: root, IsPrimary: true},
	}
	tc.Source.ActiveRootID = "r1"
	tc.Host.SessionScratchDir = filepath.Join(root, "scratch")
	tc.Host.SessionOutputDir = filepath.Join(base, "output")
	for _, readOnly := range []bool{false, true} {
		roots, specs := buildPythonRoots(t.Context(), nil, tc, "command", readOnly)
		for _, folder := range []struct{ label, dir string }{{"My App", root}, {"scratch", tc.Host.SessionScratchDir}, {"output", tc.Host.SessionOutputDir}} {
			for _, suffix := range []string{"", "/nested/file.py", "/ a file.py ", "/@api/$literal.py"} {
				req := portablepython.ToolRequest{Script: folder.dir + suffix, Roots: roots, RootSpecs: specs}
				if got, want := pythonGuestScript(req), "/workspace/@"+folder.label+suffix; got != want {
					t.Errorf("script(%q) = %q, want %q", req.Script, got, want)
				}
			}
		}
		for _, literal := range []string{" relative.py ", "$my_app/check.py", "@scratch/check.py", " @scratch/check.py ", filepath.Join(base, "unmounted", "a.py")} {
			req := portablepython.ToolRequest{Script: literal, Roots: roots, RootSpecs: specs}
			if got := pythonGuestScript(req); got != literal {
				t.Errorf("literal script %q resolved to %q", literal, got)
			}
		}
	}
}

func TestPythonGuestEnvironmentUsesOnlyCommandExportsAndBindings(t *testing.T) {
	t.Parallel()
	var tc tools.ToolContext
	tc.Source.Roots = []projectroot.RootRef{{ID: "r-api", Label: "api", Variable: "api", Path: t.TempDir()}}
	tc.Host.SessionScratchDir = t.TempDir()
	ctx := toolexecution.WithSecretBindings(t.Context(), map[string]string{"api": "fixture-secret-reference", "API_KEY": "fixture-unshared-reference"})
	for _, exports := range []map[string]string{nil, {"api": "explicit value"}, {"api": tc.Source.Roots[0].Path}, {"api": ""}} {
		env, err := guestEnvironment(ctx, nil, tc, exports)
		testutil.FailErr(t, "build command guest environment", err)
		want, ok := exports["api"]
		if !ok {
			want = "fixture-secret-reference"
		}
		if len(env) != 2 || env["api"] != want || env["API_KEY"] != "fixture-unshared-reference" {
			t.Fatalf("unexpected folder and secret bindings: %v", env)
		}
	}
}
