package projectpaths_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestFolderVariablesCallerResolutionAndCwd(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	apiDir := filepath.Join(base, "api")
	subDir := filepath.Join(apiDir, "sub")
	dashDir := filepath.Join(base, "Grafana Dash")
	scratchDir := filepath.Join(base, "scratch")
	outputDir := filepath.Join(base, "output")
	for _, d := range []string{subDir, dashDir, scratchDir, outputDir} {
		testutil.FailErr(t, "mkdir "+d, os.MkdirAll(d, 0o755))
	}

	roots := []projectroot.RootRef{
		{ID: "r-dash", Label: "Grafana Dash", Variable: "grafana_dash", Path: dashDir, IsPrimary: true},
		{ID: "r-api", Label: "api", Variable: "api", Path: apiDir},
		{ID: "r-out", Label: "outside", Outside: true},
	}
	var tc tools.ToolContext
	tc.Source.Roots = roots
	tc.Source.ActiveRootID = "r-dash"
	tc.Host.SessionScratchDir = scratchDir
	tc.Host.SessionOutputDir = outputDir

	vars := projectpaths.FolderVariables(tc)
	if vars["grafana_dash"] != dashDir || vars["api"] != apiDir || vars["scratch"] != scratchDir || vars["output"] != outputDir {
		t.Fatalf("FolderVariables = %+v", vars)
	}
	if _, hasOutside := vars["outside"]; hasOutside {
		t.Fatalf("outside namespace must not receive a variable: %+v", vars)
	}

	// Worker with a branch gets branch directories via BranchDirForID.
	branchDir := filepath.Join(base, "worker-branch")
	workerTC := tc
	workerTC.Source.WorkerBranchRoot = branchDir
	workerVars := projectpaths.FolderVariables(workerTC)
	wantAPISub, err := projectroot.BranchDirForID("r-api")
	testutil.FailErr(t, "BranchDirForID", err)
	if got, want := workerVars["api"], filepath.Join(branchDir, wantAPISub); got != want {
		t.Fatalf("worker api var = %q, want %q", got, want)
	}

	// CommandCwd accepts $api, $api/sub, @api, absolute path; rejects unknown $nope.
	abs, _, err := projectpaths.CommandCwd(t.Context(), tc, "$api")
	testutil.FailErr(t, "CommandCwd $api", err)
	if abs != apiDir {
		t.Fatalf("CommandCwd($api) = %q, want %q", abs, apiDir)
	}
	abs, _, err = projectpaths.CommandCwd(t.Context(), tc, "$api/sub")
	testutil.FailErr(t, "CommandCwd $api/sub", err)
	if abs != subDir {
		t.Fatalf("CommandCwd($api/sub) = %q, want %q", abs, subDir)
	}
	abs, _, err = projectpaths.CommandCwd(t.Context(), tc, "@api")
	testutil.FailErr(t, "CommandCwd @api", err)
	if abs != apiDir {
		t.Fatalf("CommandCwd(@api) = %q, want %q", abs, apiDir)
	}
	abs, _, err = projectpaths.CommandCwd(t.Context(), tc, subDir)
	testutil.FailErr(t, "CommandCwd abs", err)
	if abs != subDir {
		t.Fatalf("CommandCwd(abs) = %q, want %q", abs, subDir)
	}
	_, _, err = projectpaths.CommandCwd(t.Context(), tc, "$nope")
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.CwdOutOfScope {
		t.Fatalf("CommandCwd($nope) err = %v, want CWD_OUT_OF_SCOPE", err)
	}
}
