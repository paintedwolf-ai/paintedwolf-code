package toolhost

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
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
