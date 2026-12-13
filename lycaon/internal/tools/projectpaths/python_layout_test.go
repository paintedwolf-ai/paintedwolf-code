package projectpaths

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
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
			t.Fatal(err)
		}
	}

	tc := tools.ToolContext{
		Source: tools.ToolSourceContext{
			ActiveRootID: "api",
			Roots: []projectroot.RootRef{
				{ID: "api", Label: "API", Variable: "api", Path: apiDir, IsPrimary: true},
				{ID: "web", Label: "Web", Variable: "web", Path: webDir},
				{ID: "reserved", Label: "Dev", Variable: "dev", Path: "/dev/sub"},
			},
		},
		Host: tools.ToolHostContext{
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
		Source: tools.ToolSourceContext{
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
		Source: tools.ToolSourceContext{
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
		t.Fatal(err)
	}
	filePath := filepath.Join(subDir, "check.py")
	if err := os.WriteFile(filePath, []byte("print('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tc := tools.ToolContext{
		Source: tools.ToolSourceContext{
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
	if !errors.As(err, &rej) || rej.Code != "CWD_NOT_DIRECTORY" {
		t.Fatalf("expected CWD_NOT_DIRECTORY for regular file, got %v", err)
	}

	// Missing directory as cwd must fail with CWD_NOT_DIRECTORY.
	_, err = BindPythonCWD(context.Background(), tc, layout, "$api/missing")
	if !errors.As(err, &rej) || rej.Code != "CWD_NOT_DIRECTORY" {
		t.Fatalf("expected CWD_NOT_DIRECTORY for missing dir, got %v", err)
	}

	// Outside path as cwd must fail with CWD_OUT_OF_SCOPE.
	_, err = BindPythonCWD(context.Background(), tc, layout, "/outside/nope")
	if !errors.As(err, &rej) || rej.Code != "CWD_OUT_OF_SCOPE" {
		t.Fatalf("expected CWD_OUT_OF_SCOPE for outside path, got %v", err)
	}
}
