package portablepython_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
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
	testutil.FailErr(t, "write test_clean.py", os.WriteFile(filepath.Join(apiDir, "test_clean.py"), []byte("def test_ok():\n    assert 1 + 1 == 2\n"), 0o644))
	testutil.FailErr(t, "write test_stage1.py", os.WriteFile(filepath.Join(apiDir, "test_stage1.py"), []byte(stage1Py), 0o644))
	testutil.FailErr(t, "write test_stage2_fail.py", os.WriteFile(filepath.Join(apiDir, "test_stage2_fail.py"), []byte(stage2FailPy), 0o644))

	invokeCmd := func(t *testing.T, cmd string) (string, *tools.ToolInvocationOut) {
		t.Helper()
		callOut := &tools.ToolInvocationOut{}
		raw, err := fixture.Invoke(t, context.Background(), "command", map[string]any{
			"command": cmd,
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
		testutil.FailErr(t, "run managed command: "+cmd, err)
		return raw, callOut
	}

	t.Run("controlled locale aggregates ordered outside paths across failed later stage", func(t *testing.T) {
		raw, callOut := invokeCmd(t, "LANG=C LC_ALL=C pytest -q test_stage1.py && LANG=C LC_ALL=C pytest -q test_stage2_fail.py")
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
	})

	t.Run("normal inherited locale succeeds on clean pytest with and without pytest.ini", func(t *testing.T) {
		testutil.FailErr(t, "write test_clean_then_open.py", os.WriteFile(filepath.Join(apiDir, "test_clean_then_open.py"), []byte(
			"def test_ok_with_later_open():\n    try:\n        open('/opt/later_explicit.txt')\n    except OSError:\n        pass\n    assert 1 + 1 == 2\n",
		), 0o644))

		var noIniAttempts int32
		for _, tc := range []struct {
			name    string
			withIni bool
			target  string
		}{
			{"with_ini", true, "test_clean.py"},
			{"without_ini", false, "test_clean.py"},
			{"without_ini_later_explicit_open", false, "test_clean_then_open.py"},
		} {
			iniPath := filepath.Join(apiDir, "pytest.ini")
			if tc.withIni {
				testutil.FailErr(t, "write pytest.ini", os.WriteFile(iniPath, []byte("[pytest]\n"), 0o644))
			} else if err := os.Remove(iniPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("remove pytest.ini: %v", err)
			}
			raw, callOut := invokeCmd(t, "pytest -q "+tc.target)
			var cmdResult struct {
				Status int `json:"status"`
			}
			testutil.FailErr(t, "decode clean pytest result", json.Unmarshal([]byte(raw), &cmdResult))
			if cmdResult.Status != 0 {
				t.Fatalf("clean pytest (%s) failed: status=%d raw=%s", tc.name, cmdResult.Status, raw)
			}
			obs := callOut.Facts.PythonOutsidePaths
			if obs != nil && obs.Summary != nil {
				t.Logf("clean pytest (%s) inherited-locale observations: attempts=%d hasOmitted=%v samples=%+v",
					tc.name, obs.Summary.Attempts, obs.Summary.HasOmitted, obs.Summary.Samples)
			}
			if tc.name == "without_ini" && obs != nil && obs.Summary != nil {
				noIniAttempts = obs.Summary.Attempts
			}
			if tc.name == "without_ini_later_explicit_open" {
				if obs.Empty() || !obs.Summary.HasOmitted {
					t.Fatalf("without_ini_later_explicit_open expected saturated HasOmitted=true, got %+v", obs)
				}
				if noIniAttempts > 0 && obs.Summary.Attempts <= noIniAttempts {
					t.Fatalf("expected attempts to increase after later explicit open: baseline=%d got=%d", noIniAttempts, obs.Summary.Attempts)
				}
				gc := oar.NewGuardContext()
				policyfacts.ObservePythonOutsidePaths(context.Background(), gc, obs)
				pathsDisplay, _ := gc.ObservationData["python_outside_paths_display"].(string)
				if !strings.HasSuffix(pathsDisplay, ", …") || len(pathsDisplay) > 128 {
					t.Fatalf("expected bounded omission marker in screened display, got %q (len=%d)", pathsDisplay, len(pathsDisplay))
				}
			}
		}
	})
}
