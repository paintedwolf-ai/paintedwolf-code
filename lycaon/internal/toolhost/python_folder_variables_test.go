package toolhost

import (
	"context"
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

func TestPythonFolderEnvIncludesUsableHostPathsAndResolvesFields(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	apiDir := filepath.Join(base, "api")
	scratchDir := filepath.Join(base, "scratch")
	outputDir := filepath.Join(base, "output")
	testutil.FailErr(t, "mkdir api", os.MkdirAll(filepath.Join(apiDir, "tools"), 0o755))
	testutil.FailErr(t, "write check.py", os.WriteFile(filepath.Join(apiDir, "tools", "check.py"), []byte("print('ok')\n"), 0o644))
	testutil.FailErr(t, "mkdir scratch", os.MkdirAll(scratchDir, 0o755))
	testutil.FailErr(t, "mkdir output", os.MkdirAll(outputDir, 0o755))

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

	layout := projectpaths.BuildPythonLayout(tc, false)
	env := layout.FolderEnv()
	if env["api"] != filepath.ToSlash(apiDir) {
		t.Fatalf("env[api] = %q, want %q", env["api"], filepath.ToSlash(apiDir))
	}
	if env["scratch"] != filepath.ToSlash(scratchDir) {
		t.Fatalf("env[scratch] = %q, want %q", env["scratch"], filepath.ToSlash(scratchDir))
	}
	if env["output"] != filepath.ToSlash(outputDir) {
		t.Fatalf("env[output] = %q, want %q", env["output"], filepath.ToSlash(outputDir))
	}
	if env["vault"] != filepath.ToSlash(filepath.Clean(restrictedDir)) {
		t.Fatalf("restricted folder with representable path must be bound in env: got %q", env["vault"])
	}
	if _, leaked := env["outside"]; leaked {
		t.Fatalf("outside namespace leaked into python env: %+v", env)
	}

	gotCwd, err := projectpaths.BindPythonCWD(t.Context(), tc, layout, "$api")
	testutil.FailErr(t, "bind cwd $api", err)
	if gotCwd.GuestPath != filepath.ToSlash(apiDir) {
		t.Fatalf("cwd = %q, want %q", gotCwd.GuestPath, filepath.ToSlash(apiDir))
	}

	gotScript, err := projectpaths.BindPythonScript(t.Context(), tc, layout, gotCwd, "$api/tools/check.py")
	testutil.FailErr(t, "bind script $api/tools/check.py", err)
	wantScript := filepath.ToSlash(filepath.Join(apiDir, "tools", "check.py"))
	if gotScript.GuestPath != wantScript {
		t.Fatalf("script = %q, want %q", gotScript.GuestPath, wantScript)
	}

	if _, err := projectpaths.BindPythonCWD(t.Context(), tc, layout, "$nope"); err == nil {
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
	workerTC.Source.BranchWorkspace = testNoopBranchWorkspace{}

	seededVars := projectpaths.FolderVariables(workerTC)
	apiSeeded := seededVars["api"]
	if apiSeeded == "" {
		t.Fatalf("expected seeded api variable for worker, got %+v", seededVars)
	}
	testutil.FailErr(t, "mkdir worker api tools", os.MkdirAll(filepath.Join(apiSeeded, "tools"), 0o755))
	testutil.FailErr(t, "write worker check.py", os.WriteFile(filepath.Join(apiSeeded, "tools", "check.py"), []byte("print('ok')\n"), 0o644))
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

	scriptApproval, err := tools.ApprovalFolderVariablePath(workerTC, "$api/tools/check.py")
	testutil.FailErr(t, "python script approval", err)
	layout := projectpaths.BuildPythonLayout(workerTC, false)
	roots, _ := buildPythonRoots(t.Context(), nil, workerTC, layout)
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
	boundCwd, err := projectpaths.BindPythonCWD(t.Context(), workerTC, layout, "$api")
	testutil.FailErr(t, "bind worker python cwd", err)
	boundScript, err := projectpaths.BindPythonScript(t.Context(), workerTC, layout, boundCwd, "$api/tools/check.py")
	testutil.FailErr(t, "bind worker python script", err)
	execTarget := filepath.Join(apiHostDir, "tools", "check.py")
	if boundScript.GuestPath != filepath.ToSlash(execTarget) {
		t.Fatalf("boundScript.GuestPath = %q, want %q", boundScript.GuestPath, filepath.ToSlash(execTarget))
	}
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
	scratchDir := filepath.Join(base, "scratch")
	outputDir := filepath.Join(base, "output")
	for _, dir := range []string{root, scratchDir, outputDir} {
		testutil.FailErr(t, "mkdir nested", os.MkdirAll(filepath.Join(dir, "nested"), 0o755))
		testutil.FailErr(t, "write file.py", os.WriteFile(filepath.Join(dir, "nested", "file.py"), []byte("pass\n"), 0o644))
	}
	tc.Source.Roots = []projectroot.RootRef{
		{ID: "r1", Label: "My App", Variable: "my_app", Path: root, IsPrimary: true},
	}
	tc.Source.ActiveRootID = "r1"
	tc.Host.SessionScratchDir = scratchDir
	tc.Host.SessionOutputDir = outputDir

	layout := projectpaths.BuildPythonLayout(tc, false)
	defaultCwd, err := projectpaths.BindPythonCWD(t.Context(), tc, layout, "")
	testutil.FailErr(t, "bind default cwd", err)

	for _, folder := range []struct{ variable, label, path string }{
		{"my_app", "My App", root},
		{"scratch", "scratch", scratchDir},
		{"output", "output", outputDir},
	} {
		for _, input := range []string{"$" + folder.variable, "${" + folder.variable + "}", "@" + folder.label, folder.path} {
			cwd, err := projectpaths.BindPythonCWD(t.Context(), tc, layout, input)
			testutil.FailErr(t, "bind cwd "+input, err)
			if cwd.GuestPath != filepath.ToSlash(folder.path) {
				t.Errorf("cwd(%q) = %q, want %q", input, cwd.GuestPath, filepath.ToSlash(folder.path))
			}
		}
		for _, input := range []string{"$" + folder.variable + "/nested/file.py", "${" + folder.variable + "}/nested/file.py", "@" + folder.label + "/nested/file.py", folder.path + "/nested/file.py"} {
			script, err := projectpaths.BindPythonScript(t.Context(), tc, layout, defaultCwd, input)
			testutil.FailErr(t, "bind script "+input, err)
			want := filepath.ToSlash(filepath.Join(folder.path, "nested", "file.py"))
			if script.GuestPath != want {
				t.Errorf("script(%q) = %q, want %q", input, script.GuestPath, want)
			}
		}
	}
	for _, input := range []string{"$missing/sub", "${missing}/sub", "$1bad/sub", "${bad-name}/sub", "@unknown/sub"} {
		if _, err := projectpaths.BindPythonCWD(t.Context(), tc, layout, input); err == nil {
			t.Errorf("unknown/invalid cwd %q resolved", input)
		}
		if _, err := projectpaths.BindPythonScript(t.Context(), tc, layout, defaultCwd, input); err == nil {
			t.Errorf("unknown/invalid script %q resolved", input)
		}
	}
}

func TestPythonFolderVariableTakesPrecedenceOverSameNamedSecret(t *testing.T) {
	var tc tools.ToolContext
	apiDir := t.TempDir()
	tc.Source.Roots = []projectroot.RootRef{
		{ID: "r-api", Label: "api", Variable: "api", Path: apiDir},
	}
	ctx := toolexecution.WithSecretBindings(t.Context(), map[string]string{
		"api": "fixture-secret-reference", "API_KEY": "fixture-unshared-reference",
	})
	layout := projectpaths.BuildPythonLayout(tc, false)
	env, err := guestEnvironment(ctx, nil, tc, layout.FolderEnv())
	testutil.FailErr(t, "build folder and secret environment", err)
	if env["api"] != filepath.ToSlash(apiDir) || env["API_KEY"] != "fixture-unshared-reference" {
		t.Fatalf("unexpected folder and secret bindings: %v", env)
	}
}

type testNoopBranchWorkspace struct{}

func (testNoopBranchWorkspace) ValidateMeta(context.Context) error          { return nil }
func (testNoopBranchWorkspace) EnsureParents(context.Context, string) error { return nil }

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
		roots, specs := buildPythonRoots(ctx, b, tc, projectpaths.BuildPythonLayout(tc, true))
		if len(roots) != 1 || len(specs) != 1 || roots[0].AdmitListLink == nil || roots[0].AdmitPath == nil {
			t.Fatalf("missing restricted Python root for tokens %+v", tokens)
		}
		if specs[0].Materialize != nil {
			t.Fatalf("project root spec unexpectedly attached Materialize hook: %+v", specs[0])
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

	// Retained output directory specs must attach the Materialize hook.
	outDir := t.TempDir()
	tcOut := tc
	tcOut.Host.SessionOutputDir = outDir
	_, outSpecs := buildPythonRoots(t.Context(), b, tcOut, projectpaths.BuildPythonLayout(tcOut, true))
	var sawOutputSpec bool
	for _, spec := range outSpecs {
		if spec.ID == "output" || spec.Label == "output" || spec.Materialize != nil {
			sawOutputSpec = true
			if spec.Materialize == nil {
				t.Fatalf("output root spec %+v missing Materialize hook", spec)
			}
		}
	}
	if !sawOutputSpec {
		t.Fatalf("expected retained output root spec with Materialize hook in %+v", outSpecs)
	}
}
