package portablepython_test

import (
	"context"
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
    try:
        open('/etc/hosts')
    except OSError:
        pass
`
	stage2FailPy := `def test_stage2_outside_probe_then_fail():
    for p in ('/etc/hosts', '/opt/stage2_missing.txt'):
        try:
            open(p)
        except OSError:
            pass
    assert False, "stage2_intentional_failure"
`
	testutil.FailErr(t, "write test_stage1.py", os.WriteFile(filepath.Join(apiDir, "test_stage1.py"), []byte(stage1Py), 0o644))
	testutil.FailErr(t, "write test_stage2_fail.py", os.WriteFile(filepath.Join(apiDir, "test_stage2_fail.py"), []byte(stage2FailPy), 0o644))

	callOut := &tools.ToolInvocationOut{}
	_, err = fixture.Invoke(t, context.Background(), "command", map[string]any{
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

	got := callOut.Facts.PythonOutsidePaths
	if got.Empty() || got.Summary.Attempts < 3 || len(got.Summary.Samples) != 2 {
		t.Fatalf("real command outside paths = %+v, want attempts>=3 and 2 ordered samples", got)
	}
	if got.Summary.Samples[0].Path != "/etc/hosts" || got.Summary.Samples[1].Path != "/opt/stage2_missing.txt" {
		t.Fatalf("real command sample order = %+v, want [/etc/hosts, /opt/stage2_missing.txt]", got.Summary.Samples)
	}
	wantVars := []string{"api", "repo", "scratch"}
	if !reflect.DeepEqual(got.FolderVars, wantVars) {
		t.Fatalf("real command FolderVars = %v, want %v", got.FolderVars, wantVars)
	}
}
