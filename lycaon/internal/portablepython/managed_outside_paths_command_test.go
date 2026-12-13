package portablepython_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestManagedCommandPropagatesOrderedOutsidePathsAcrossFailedLaterStage(t *testing.T) {
	svc := newRealPortablePythonService(t)
	stockCatalog := extpackstest.StockCatalog(t)
	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		Catalog:        stockCatalog,
		PortablePython: svc,
	})
	testutil.FailErr(t, "construct toolhost runtime", err)
	fixture := programtest.New(t, programtest.Options{})
	original := fixture.Runtime
	testutil.FailErr(t, "configure command program services", rt.Commands.SetProgramServices(toolhost.ProgramServices{
		Recorder:       fixture.Recorder,
		Blobs:          original.Blobs,
		Projector:      original.Projector,
		Progress:       original.Progress,
		Sessions:       original.Sessions,
		Provenance:     original.Provenance,
		SourceObserver: original.SourceObserver,
	}))

	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	apiDir := filepath.Join(base, "api")
	testutil.FailErr(t, "mkdir repo", os.MkdirAll(repoDir, 0o755))
	testutil.FailErr(t, "mkdir api", os.MkdirAll(apiDir, 0o755))

	stage1Py := `def test_stage1_outside_probe():
    for p in ('/opt/stage1_only.txt', '/etc/hosts'):
        try:
            open(p)
        except OSError:
            pass
`
	stage2FailPy := `def test_stage2_outside_probe_then_fail():
    for p in ('/etc/hosts', '/opt/stage2_only.txt'):
        try:
            open(p)
        except OSError:
            pass
    assert False, "stage2_intentional_failure"
`
	testutil.FailErr(t, "write pytest.ini", os.WriteFile(filepath.Join(apiDir, "pytest.ini"), []byte("[pytest]\n"), 0o644))
	testutil.FailErr(t, "write test_stage1.py", os.WriteFile(filepath.Join(apiDir, "test_stage1.py"), []byte(stage1Py), 0o644))
	testutil.FailErr(t, "write test_stage2_fail.py", os.WriteFile(filepath.Join(apiDir, "test_stage2_fail.py"), []byte(stage2FailPy), 0o644))

	callOut := &tools.ToolInvocationOut{}
	raw, err := fixture.Invoke(t, context.Background(), "command", map[string]any{
		"command": "pytest -q test_stage1.py && pytest -q test_stage2_fail.py",
	}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		tc.Identity.Agent = "implement"
		tc.Source.ActiveRootID = "r-api"
		tc.Source.Roots = []projectroot.RootRef{
			{ID: "r-repo", Label: "repo", Variable: "repo", Path: repoDir, IsPrimary: true},
			{ID: "r-api", Label: "api", Variable: "api", Path: apiDir},
		}
		tc.Effects.Out = callOut
		return rt.Registry.Run(ctx, "command", args, tc)
	})
	testutil.FailErr(t, "run real two-stage managed command", err)

	var cmdResult struct {
		Status            int               `json:"status"`
		NonzeroExecutions []json.RawMessage `json:"nonzero_executions"`
	}
	testutil.FailErr(t, "decode command result", json.Unmarshal([]byte(raw), &cmdResult))
	if cmdResult.Status == 0 || len(cmdResult.NonzeroExecutions) == 0 {
		t.Fatalf("expected non-zero failure from second stage, got status=%d nonzero=%d raw=%s",
			cmdResult.Status, len(cmdResult.NonzeroExecutions), raw)
	}

	got := callOut.Facts.PythonOutsidePaths
	if got.Empty() || got.Summary.Attempts < 4 || len(got.Summary.Samples) != 3 {
		var (
			summary    any
			folderVars []string
		)
		if got != nil {
			folderVars = got.FolderVars
			if got.Summary != nil {
				summary = *got.Summary
			}
		}
		t.Fatalf("real command outside paths = %+v (folderVars=%v), want attempts>=4 and 3 ordered samples", summary, folderVars)
	}
	wantSamples := []string{"/opt/stage1_only.txt", "/etc/hosts", "/opt/stage2_only.txt"}
	for i, want := range wantSamples {
		if got.Summary.Samples[i].Path != want {
			t.Fatalf("real command sample[%d] = %q, want %q (all=%+v)", i, got.Summary.Samples[i].Path, want, got.Summary.Samples)
		}
	}
	wantVars := []string{"api", "repo", "scratch", "output"}
	if !reflect.DeepEqual(got.FolderVars, wantVars) {
		t.Fatalf("real command FolderVars = %v, want %v", got.FolderVars, wantVars)
	}
}
