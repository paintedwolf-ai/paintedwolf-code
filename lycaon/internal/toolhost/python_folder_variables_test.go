package toolhost

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestPythonFolderEnvExcludesRestrictedAndResolvesPaths(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	apiDir := filepath.Join(base, "api")
	scratchDir := filepath.Join(base, "scratch")
	outputDir := filepath.Join(base, "output")
	testutil.FailErr(t, "mkdir api", os.MkdirAll(apiDir, 0o755))
	testutil.FailErr(t, "mkdir scratch", os.MkdirAll(scratchDir, 0o755))
	testutil.FailErr(t, "mkdir output", os.MkdirAll(outputDir, 0o755))

	// Use the host control-plane config root (always classified restricted by
	// confine) to verify exclusion from the python tool's environment.
	restrictedDir, err := configdir.Root()
	testutil.FailErr(t, "configdir.Root", err)
	if !confine.PathObservationRestricted(restrictedDir) {
		t.Fatalf("expected %q to be classified restricted", restrictedDir)
	}

	var tc tools.ToolContext
	tc.Source.Roots = []projectroot.RootRef{
		{ID: "r-api", Label: "api", Variable: "api", Path: apiDir, IsPrimary: true},
		{ID: "r-vault", Label: "vault", Variable: "vault", Path: restrictedDir},
		{ID: "r-outside", Label: "outside", Outside: true},
	}
	tc.Source.ActiveRootID = "r-api"
	tc.Host.SessionScratchDir = scratchDir
	tc.Host.SessionOutputDir = outputDir

	env := buildPythonFolderEnv(tc)
	if env["api"] != "/workspace/@api" {
		t.Fatalf("env[api] = %q, want /workspace/@api", env["api"])
	}
	if env["scratch"] != "/workspace/@scratch" {
		t.Fatalf("env[scratch] = %q, want /workspace/@scratch", env["scratch"])
	}
	if env["output"] != "/workspace/@output" {
		t.Fatalf("env[output] = %q, want /workspace/@output", env["output"])
	}
	if _, leaked := env["vault"]; leaked {
		t.Fatalf("restricted folder variable leaked into python env: %+v", env)
	}
	if _, leaked := env["outside"]; leaked {
		t.Fatalf("outside namespace leaked into python env: %+v", env)
	}

	gotScript, err := resolvePythonGuestPath(tc, "$api/tools/check.py", true)
	testutil.FailErr(t, "resolve script $api/tools/check.py", err)
	if gotScript != "/workspace/@api/tools/check.py" {
		t.Fatalf("script = %q, want /workspace/@api/tools/check.py", gotScript)
	}

	gotCwd, err := resolvePythonGuestPath(tc, "$api", false)
	testutil.FailErr(t, "resolve cwd $api", err)
	if gotCwd != "@api" {
		t.Fatalf("cwd = %q, want @api", gotCwd)
	}

	if _, err := resolvePythonGuestPath(tc, "$nope", false); err == nil {
		t.Fatal("expected unknown $nope cwd to fail")
	}
}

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
	roots, _ := buildPythonRoots(t.Context(), nil, workerTC, false)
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
	guestScript, err := resolvePythonGuestPath(workerTC, "$api/tools/check.py", true)
	testutil.FailErr(t, "resolve python guest script", err)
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

func TestPythonGuestScriptAndWorkingDirectoryAddresses(t *testing.T) {
	t.Parallel()
	var tc tools.ToolContext
	base := t.TempDir()
	root := filepath.Join(base, "app")
	tc.Source.Roots = []projectroot.RootRef{
		{ID: "r1", Label: "My App", Variable: "my_app", Path: root, IsPrimary: true},
	}
	tc.Source.ActiveRootID = "r1"
	tc.Host.SessionScratchDir = filepath.Join(base, "scratch")
	tc.Host.SessionOutputDir = filepath.Join(base, "output")
	for _, folder := range []struct{ variable, label, path string }{
		{"my_app", "My App", root},
		{"scratch", "scratch", tc.Host.SessionScratchDir},
		{"output", "output", tc.Host.SessionOutputDir},
	} {
		for _, suffix := range []string{"", "/nested/file.py"} {
			want := "@" + folder.label + suffix
			for _, input := range []string{"$" + folder.variable + suffix, want, folder.path + suffix} {
				cwd, err := resolvePythonGuestPath(tc, input, false)
				testutil.FailErr(t, "resolve cwd "+input, err)
				if cwd != want {
					t.Errorf("cwd(%q) = %q, want %q", input, cwd, want)
				}
				script, err := resolvePythonGuestPath(tc, input, true)
				testutil.FailErr(t, "resolve script "+input, err)
				if script != "/workspace/"+want {
					t.Errorf("script(%q) = %q, want /workspace/%s", input, script, want)
				}
			}
		}
	}
	for _, input := range []string{"$missing/sub", "@unknown/sub"} {
		for _, script := range []bool{false, true} {
			if _, err := resolvePythonGuestPath(tc, input, script); err == nil {
				t.Errorf("unknown address %q resolved (script=%v)", input, script)
			}
		}
	}
}

func TestPythonFolderVariableTakesPrecedenceOverSameNamedSecret(t *testing.T) {
	var tc tools.ToolContext
	tc.Source.Roots = []projectroot.RootRef{
		{ID: "r-api", Label: "api", Variable: "api", Path: t.TempDir()},
	}
	ctx := toolexecution.WithSecretBindings(t.Context(), map[string]string{
		"api": "fixture-secret-reference", "API_KEY": "fixture-unshared-reference",
	})
	env, err := guestEnvironment(ctx, nil, tc, buildPythonFolderEnv(tc))
	testutil.FailErr(t, "build folder and secret environment", err)
	if env["api"] != "/workspace/@api" || env["API_KEY"] != "fixture-unshared-reference" {
		t.Fatalf("unexpected folder and secret bindings: %v", env)
	}
}

func TestPythonRootScopeFollowsEachFrozenInvocation(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve project", err)
	for _, sub := range []string{"a", "b"} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(dir, sub), 0o755))
		testutil.FailErr(t, "file", os.WriteFile(filepath.Join(dir, sub, "f.py"), []byte("x=1"), 0o644))
	}
	var tc tools.ToolContext
	tc.Identity.Agent = "implement"
	tc.Source.ActiveRootID = "r"
	tc.Source.Roots = []projectroot.RootRef{{ID: "r", Label: "root", Path: dir, IsPrimary: true}}
	b := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{{ID: tc.ProfileID(), ReadGlobs: []string{"{self}/**", "{job}/**"}}})
	for _, tokens := range []sandbox.ScopeTokens{{Self: "a", Job: "*"}, {}, {Self: "..", Job: "b"}, {Self: "a", Job: "b"}, {Job: ".."}} {
		ctx, err := b.WithToolProfileSnapshot(sandbox.WithScopeTokens(t.Context(), tokens), tc.ProfileID())
		testutil.FailErr(t, "snapshot", err)
		roots, _ := buildPythonRoots(ctx, b, tc, true)
		if len(roots) != 1 || roots[0].AdmitListLink == nil || roots[0].AdmitPath == nil {
			t.Fatalf("missing restricted Python root for tokens %+v", tokens)
		}
		for _, sub := range []string{"a", "b"} {
			want := tokens.Self == sub || tokens.Job == sub
			file := sub + "/f.py"
			entry := roots[0].AdmitListLink(file)
			open := roots[0].AdmitPath(t.Context(), file, false, false)
			list := roots[0].AdmitPath(t.Context(), sub, false, true)
			if (entry == nil) != want || (open == nil) != want || (list == nil) != want {
				t.Fatalf("tokens %+v path %s want %v, link=%v open=%v list=%v", tokens, file, want, entry, open, list)
			}
		}
	}
}
