package projectpaths

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestBuildPythonLayoutReservedAmbiguousAndSlash(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	apiDir := filepath.Join(tmp, "api")
	webDir := filepath.Join(tmp, "web")
	scratchDir := filepath.Join(tmp, "scratch")
	outputDir := filepath.Join(tmp, "output")
	for _, d := range []string{apiDir, webDir, scratchDir, outputDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			testutil.FailErr(t, "create directory", err)
		}
	}

	tc := tools.ToolContext{
		Source: tools.InvocationSource{
			ActiveRootID: "api",
			Roots: []projectroot.RootRef{
				{ID: "api", Label: "API", Variable: "api", Path: apiDir, IsPrimary: true},
				{ID: "web", Label: "Web", Variable: "web", Path: webDir},
				{ID: "reserved", Label: "Dev", Variable: "dev", Path: "/dev/sub"},
			},
		},
		Host: tools.InvocationHost{
			SessionScratchDir: scratchDir,
			SessionOutputDir:  outputDir,
		},
	}

	layout := BuildPythonLayout(tc, false)
	env := layout.FolderEnv()
	if env["api"] != filepath.ToSlash(apiDir) {
		t.Fatalf("api env = %q, want %q", env["api"], filepath.ToSlash(apiDir))
	}
	if env["web"] != filepath.ToSlash(webDir) {
		t.Fatalf("web env = %q, want %q", env["web"], filepath.ToSlash(webDir))
	}
	if env["scratch"] != filepath.ToSlash(scratchDir) {
		t.Fatalf("scratch env = %q, want %q", env["scratch"], filepath.ToSlash(scratchDir))
	}
	if env["output"] != filepath.ToSlash(outputDir) {
		t.Fatalf("output env = %q, want %q", env["output"], filepath.ToSlash(outputDir))
	}
	if _, ok := env["dev"]; ok {
		t.Fatalf("reserved root must be omitted from FolderEnv, got %+v", env)
	}

	// Ambiguous same-path attachments with distinct identities block both.
	ambTC := tools.ToolContext{
		Source: tools.InvocationSource{
			ActiveRootID: "r1",
			Roots: []projectroot.RootRef{
				{ID: "r1", Label: "One", Variable: "one", Path: apiDir, IsPrimary: true},
				{ID: "r2", Label: "Two", Variable: "two", Path: apiDir},
				{ID: "ok", Label: "Web", Variable: "web", Path: webDir},
			},
		},
	}
	ambLayout := BuildPythonLayout(ambTC, false)
	if ambLayout.DefaultEntry != nil || ambLayout.DefaultBlockedReason != PythonMountBlockedAmbiguous {
		t.Fatalf("expected ambiguous default block, got default=%+v reason=%q", ambLayout.DefaultEntry, ambLayout.DefaultBlockedReason)
	}
	if _, err := BindPythonCWD(context.Background(), ambTC, ambLayout, ""); err == nil {
		t.Fatal("expected refusal when default cwd is ambiguous")
	}
	if bound, err := BindPythonCWD(context.Background(), ambTC, ambLayout, "$web"); err != nil || bound.RootID != "ok" {
		t.Fatalf("unaffected root should still bind: bound=%+v err=%v", bound, err)
	}

	// Slash root remains usable outside reserved subtrees.
	slashTC := tools.ToolContext{
		Source: tools.InvocationSource{
			ActiveRootID: "slash",
			Roots: []projectroot.RootRef{
				{ID: "slash", Label: "Root", Variable: "root", Path: "/", IsPrimary: true},
			},
		},
	}
	slashLayout := BuildPythonLayout(slashTC, true)
	if !slashLayout.HasSlashMount {
		t.Fatal("expected HasSlashMount=true for / root")
	}
	if _, _, ok := slashLayout.MatchAbsolute("/packages/fonts/DejaVuSans.ttf"); ok {
		t.Fatal("reserved subtree under slash mount must not match document layout")
	}
}

func TestBindPythonCWDAndScript(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	apiDir := filepath.Join(tmp, "api")
	subDir := filepath.Join(apiDir, "tests")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	filePath := filepath.Join(subDir, "check.py")
	if err := os.WriteFile(filePath, []byte("print('ok')\n"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}

	tc := tools.ToolContext{
		Source: tools.InvocationSource{
			ActiveRootID: "api",
			Roots: []projectroot.RootRef{
				{ID: "api", Label: "API", Variable: "api", Path: apiDir, IsPrimary: true},
			},
		},
	}
	layout := BuildPythonLayout(tc, false)

	cwd, err := BindPythonCWD(context.Background(), tc, layout, "$api/tests")
	if err != nil {
		t.Fatalf("BindPythonCWD($api/tests): %v", err)
	}
	if cwd.RootID != "api" || cwd.RelPath != "tests" || cwd.GuestPath != filepath.ToSlash(subDir) {
		t.Fatalf("unexpected bound cwd: %+v", cwd)
	}

	script, err := BindPythonScript(context.Background(), tc, layout, cwd, "check.py")
	if err != nil {
		t.Fatalf("BindPythonScript(check.py): %v", err)
	}
	if script.RootID != "api" || script.RelPath != "tests/check.py" || script.GuestPath != filepath.ToSlash(filePath) || script.Submitted != "check.py" {
		t.Fatalf("unexpected bound script: %+v", script)
	}

	// Regular file as cwd must fail with CWD_NOT_DIRECTORY.
	_, err = BindPythonCWD(context.Background(), tc, layout, "$api/tests/check.py")
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != policycode.CwdNotDirectory {
		t.Fatalf("expected CWD_NOT_DIRECTORY for regular file, got %v", err)
	}

	// Missing directory as cwd must fail with CWD_NOT_DIRECTORY.
	_, err = BindPythonCWD(context.Background(), tc, layout, "$api/missing")
	if !errors.As(err, &rej) || rej.Code != policycode.CwdNotDirectory {
		t.Fatalf("expected CWD_NOT_DIRECTORY for missing dir, got %v", err)
	}

	// Outside path as cwd must fail with CWD_OUT_OF_SCOPE.
	_, err = BindPythonCWD(context.Background(), tc, layout, "/outside/nope")
	if !errors.As(err, &rej) || rej.Code != policycode.CwdOutOfScope {
		t.Fatalf("expected CWD_OUT_OF_SCOPE for outside path, got %v", err)
	}

	// Missing script must be rejected before approval.
	if _, err := BindPythonScript(context.Background(), tc, layout, cwd, "does-not-exist.py"); err == nil {
		t.Fatal("expected missing script to fail binding")
	}

	// Directory as script must be rejected (non-regular file).
	if _, err := BindPythonScript(context.Background(), tc, layout, cwd, "$api/tests"); err == nil {
		t.Fatal("expected directory script to fail binding")
	}
}

func TestTrailingSpaceCWDAndRevalidationAfterReplacementAndBranchSwitch(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	apiDir := filepath.Join(tmp, "api")
	dirPlain := filepath.Join(apiDir, "dir")
	dirSpace := filepath.Join(apiDir, "dir ")
	for _, d := range []string{dirPlain, dirSpace} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			testutil.FailErr(t, "create directory", err)
		}
	}
	plainScript := filepath.Join(dirPlain, "check.py")
	spaceScript := filepath.Join(dirSpace, "check.py")
	if err := os.WriteFile(plainScript, []byte("print('plain')\n"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if err := os.WriteFile(spaceScript, []byte("print('space')\n"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}

	tc := tools.ToolContext{
		Source: tools.InvocationSource{
			ActiveRootID: "api",
			Roots: []projectroot.RootRef{
				{ID: "api", Label: "API", Variable: "api", Path: apiDir, IsPrimary: true},
			},
		},
	}
	layout := BuildPythonLayout(tc, false)

	cwdSpace, err := BindPythonCWD(context.Background(), tc, layout, "$api/dir ")
	if err != nil {
		t.Fatalf("BindPythonCWD($api/dir ): %v", err)
	}
	if cwdSpace.RelPath != "dir " || cwdSpace.GuestPath != filepath.ToSlash(dirSpace) {
		t.Fatalf("trailing-space cwd was trimmed: %+v", cwdSpace)
	}
	scriptSpace, err := BindPythonScript(context.Background(), tc, layout, cwdSpace, "check.py")
	if err != nil {
		t.Fatalf("BindPythonScript in trailing-space cwd: %v", err)
	}
	if scriptSpace.RelPath != "dir /check.py" || scriptSpace.GuestPath != filepath.ToSlash(spaceScript) {
		t.Fatalf("script bound to wrong dir: %+v", scriptSpace)
	}
	if scriptSpace.BackingIdentity == "" {
		t.Fatal("expected non-empty lossless backing identity")
	}

	// Revalidation succeeds while target is unchanged.
	if err := RevalidatePythonBoundTarget(context.Background(), tc, layout, scriptSpace); err != nil {
		t.Fatalf("revalidation should pass for unchanged script: %v", err)
	}

	// Replacing the script file with a new inode invalidates revalidation.
	tmpNew := filepath.Join(dirSpace, "check.py.new")
	if err := os.WriteFile(tmpNew, []byte("print('replaced')\n"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if err := os.Rename(tmpNew, spaceScript); err != nil {
		testutil.FailErr(t, "os.Rename failed", err)
	}
	if err := RevalidatePythonBoundTarget(context.Background(), tc, layout, scriptSpace); err == nil {
		t.Fatal("expected revalidation to reject replaced script file")
	}

	// Switching worker branch invalidates revalidation.
	branchRoot := filepath.Join(tmp, "worker-branch")
	if err := os.MkdirAll(branchRoot, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	switchedTC := tc
	switchedTC.Source.WorkerBranchRoot = branchRoot
	switchedLayout := BuildPythonLayout(switchedTC, false)
	if err := RevalidatePythonBoundTarget(context.Background(), switchedTC, switchedLayout, cwdSpace); err == nil {
		t.Fatal("expected revalidation to reject branch switch")
	}
}

func TestPythonFieldVariableGrammarVirtualRootsAndLiteralPrefix(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	apiDir := filepath.Join(tmp, "api")
	scratchDir := filepath.Join(tmp, "scratch")
	outputDir := filepath.Join(tmp, "output")
	ambDir := filepath.Join(tmp, "amb")
	literalDollarDir := filepath.Join(apiDir, "$api")
	literalBadDir := filepath.Join(apiDir, "$1bad")
	literalBracedDir := filepath.Join(apiDir, "${api}")
	for _, d := range []string{
		filepath.Join(apiDir, "sub"),
		filepath.Join(scratchDir, "sub"),
		filepath.Join(outputDir, "sub"),
		ambDir,
		literalDollarDir,
		literalBadDir,
		literalBracedDir,
	} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(d, 0o755))
	}
	for _, f := range []string{
		filepath.Join(apiDir, "sub", "run.py"),
		filepath.Join(scratchDir, "sub", "run.py"),
		filepath.Join(outputDir, "sub", "run.py"),
		filepath.Join(literalDollarDir, "run.py"),
		filepath.Join(literalBadDir, "run.py"),
		filepath.Join(literalBracedDir, "run.py"),
		filepath.Join(apiDir, "@literal.py"),
	} {
		testutil.FailErr(t, "write file", os.WriteFile(f, []byte("pass\n"), 0o644))
	}

	tc := tools.ToolContext{
		Source: tools.InvocationSource{
			ActiveRootID: "api",
			Roots: []projectroot.RootRef{
				{ID: "api", Label: "API", Variable: "api", Path: apiDir, IsPrimary: true},
				{ID: "reserved", Label: "Dev", Variable: "dev", Path: "/dev/sub"},
				{ID: "amb1", Label: "Amb1", Variable: "amb1", Path: ambDir},
				{ID: "amb2", Label: "Amb2", Variable: "amb2", Path: ambDir},
			},
		},
		Host: tools.InvocationHost{
			SessionScratchDir: scratchDir,
			SessionOutputDir:  outputDir,
		},
	}
	layout := BuildPythonLayout(tc, false)
	ctx := context.Background()
	defaultCWD, err := BindPythonCWD(ctx, tc, layout, "")
	testutil.FailErr(t, "bind default cwd", err)

	// Bare and braced project + virtual roots bind identically.
	for _, tcRoot := range []struct {
		variable string
		rootID   string
		dir      string
	}{
		{"api", "api", apiDir},
		{"scratch", projectroot.VirtualScratchLabel, scratchDir},
		{"output", projectroot.VirtualOutputLabel, outputDir},
	} {
		for _, cwdIn := range []string{"$" + tcRoot.variable + "/sub", "${" + tcRoot.variable + "}/sub"} {
			got, err := BindPythonCWD(ctx, tc, layout, cwdIn)
			testutil.FailErr(t, "BindPythonCWD "+cwdIn, err)
			if got.RootID != tcRoot.rootID || got.GuestPath != filepath.ToSlash(filepath.Join(tcRoot.dir, "sub")) {
				t.Errorf("BindPythonCWD(%q) = %+v, want root=%s dir=%s", cwdIn, got, tcRoot.rootID, tcRoot.dir)
			}
		}
		for _, scriptIn := range []string{"$" + tcRoot.variable + "/sub/run.py", "${" + tcRoot.variable + "}/sub/run.py"} {
			got, err := BindPythonScript(ctx, tc, layout, defaultCWD, scriptIn)
			testutil.FailErr(t, "BindPythonScript "+scriptIn, err)
			if got.RootID != tcRoot.rootID || got.GuestPath != filepath.ToSlash(filepath.Join(tcRoot.dir, "sub", "run.py")) {
				t.Errorf("BindPythonScript(%q) = %+v, want root=%s", scriptIn, got, tcRoot.rootID)
			}
		}
	}

	// Invalid shell variable names are rejected by the shared grammar.
	var rej *toolrejection.ToolReject
	for _, bad := range []string{"$1bad", "${1bad}", "${bad-name}", "$a-b/sub", "${}", "${api}tail", "$"} {
		_, err := BindPythonCWD(ctx, tc, layout, bad)
		if !errors.As(err, &rej) || rej.Code != policycode.CwdOutOfScope {
			t.Errorf("BindPythonCWD(%q) err = %v, want CWD_OUT_OF_SCOPE", bad, err)
		}
		_, err = BindPythonScript(ctx, tc, layout, defaultCWD, bad)
		if !errors.As(err, &rej) || rej.Code != policycode.ToolArgsInvalid {
			t.Errorf("BindPythonScript(%q) err = %v, want TOOL_ARGS_INVALID", bad, err)
		}
	}

	// Unavailable (reserved and ambiguous) roots are refused for both bare and braced forms.
	for _, unavail := range []string{"$dev", "${dev}", "$amb1", "${amb1}", "$amb2/sub", "${amb2}/sub"} {
		_, err := BindPythonCWD(ctx, tc, layout, unavail)
		if !errors.As(err, &rej) || rej.Code != policycode.CwdOutOfScope {
			t.Errorf("BindPythonCWD(%q) err = %v, want CWD_OUT_OF_SCOPE", unavail, err)
		}
		_, err = BindPythonScript(ctx, tc, layout, defaultCWD, unavail+"/run.py")
		if !errors.As(err, &rej) || rej.Code != policycode.ToolArgsInvalid {
			t.Errorf("BindPythonScript(%q) err = %v, want TOOL_ARGS_INVALID", unavail, err)
		}
	}

	// Leading "./" treats "$" and "@" segments as literal relative names.
	for _, litDir := range []string{"./$api", "./${api}", "./$1bad"} {
		got, err := BindPythonCWD(ctx, tc, layout, litDir)
		testutil.FailErr(t, "BindPythonCWD "+litDir, err)
		wantRel := litDir[2:]
		if got.RootID != "api" || got.RelPath != wantRel {
			t.Errorf("BindPythonCWD(%q) = %+v, want rel=%q", litDir, got, wantRel)
		}
	}
	for _, litScript := range []string{"./$api/run.py", "./${api}/run.py", "./$1bad/run.py", "./@literal.py"} {
		got, err := BindPythonScript(ctx, tc, layout, defaultCWD, litScript)
		testutil.FailErr(t, "BindPythonScript "+litScript, err)
		wantRel := litScript[2:]
		if got.RootID != "api" || got.RelPath != wantRel {
			t.Errorf("BindPythonScript(%q) = %+v, want rel=%q", litScript, got, wantRel)
		}
	}
}
