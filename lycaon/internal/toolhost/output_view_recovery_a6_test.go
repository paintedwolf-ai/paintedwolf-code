package toolhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/bytebound"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonhttp"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

type failingOutputViewRepairer struct {
	err error
}

func (f failingOutputViewRepairer) VerifyAndRepairView(context.Context, string, string, string) error {
	return f.err
}

func (f failingOutputViewRepairer) EnsureSessionViews(context.Context, string, string) error {
	return f.err
}

func publishA6TestView(t *testing.T, f *programtest.Fixture, dataDir, occurrenceKey, payload string) (outputviews.View, string) {
	t.Helper()
	projectID := testdbseed.DefaultProjectID
	hostDir, err := project.EnsureHostDataDir(dataDir, projectID)
	testutil.FailErr(t, "ensure host data dir", err)
	blobRel := tooloutput.ToolOutputSpillRelPath(payload)
	_, err = (blobstore.Store{Root: hostDir}).PutAt(t.Context(), blobRel, strings.NewReader(payload), bytebound.Materialization(64<<20))
	testutil.FailErr(t, "store retained blob", err)
	sum := sha256.Sum256([]byte(payload))

	mgr := outputviews.New(f.Database, dataDir)
	view, err := mgr.Publish(t.Context(), outputviews.PublishRequest{
		SessionID:      f.Session,
		ProjectID:      projectID,
		OccurrenceKey:  occurrenceKey,
		BlobRelPath:    blobRel,
		BlobSHA256:     hex.EncodeToString(sum[:]),
		Representation: "json",
		Complete:       true,
		RetainedBytes:  int64(len(payload)),
		OriginalBytes:  int64(len(payload)),
		Origin:         "tool_result",
		OutputDir:      f.OutputDir,
	})
	testutil.FailErr(t, "publish view", err)
	return view, filepath.Join(f.OutputDir, filepath.FromSlash(view.RelPath))
}

func TestOutputViewsWithholdPythonMountOnRepairFailure(t *testing.T) {
	workspace := t.TempDir()
	outputDir := t.TempDir()
	stale := filepath.Join(outputDir, "results", "stale-1", "body.txt")
	testutil.FailErr(t, "mkdir stale", os.MkdirAll(filepath.Dir(stale), 0o700))
	testutil.FailErr(t, "write stale", os.WriteFile(stale, []byte("STALE_UNVERIFIED"), 0o444))

	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "s-fail", ProjectID: "p-fail", Agent: "coordinator"},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "primary", Label: "repo", Path: workspace}},
			ActiveRootID: "primary",
		},
		Host: tools.InvocationHost{
			SessionOutputDir:   outputDir,
			SessionOutputViews: failingOutputViewRepairer{err: errors.New("repair db offline")},
		},
	}
	pyReq := buildPortablePythonRequest(t.Context(), nil, pythonhttp.HTTPAuthority{}, nil, tc, "python", false)
	for _, root := range pyReq.Roots {
		if root.ID == projectroot.VirtualOutputLabel {
			t.Fatalf("expected @output root to be withheld on EnsureSessionViews failure, got %+v", pyReq.Roots)
		}
	}
	if _, exposed := pyReq.Environment[projectroot.VirtualOutputLabel]; exposed {
		t.Fatalf("expected output env var to be withheld on EnsureSessionViews failure, got %+v", pyReq.Environment)
	}
	foundWorkspace := false
	for _, root := range pyReq.Roots {
		if root.ID == "primary" {
			foundWorkspace = true
		}
	}
	if !foundWorkspace {
		t.Fatalf("expected unaffected workspace root to remain mounted: %+v", pyReq.Roots)
	}
}

// TestOutputViewsA6ActualInstalledReaderAfterRestart runs independently of
// Portable Python so installed-reader verification is never gated on a guest image.
func TestOutputViewsA6ActualInstalledReaderAfterRestart(t *testing.T) {
	f := programtest.New(t, programtest.Options{})
	dataDir := t.TempDir()
	payload := "{\n  \"status\": \"recovered-installed-a6\",\n  \"count\": 7\n}\n"
	view, derivedAbs := publishA6TestView(t, f, dataDir, "a6-installed-1", payload)

	// Tamper with derived view (same length), restart manager, and read via an
	// actual admitted installed program (`external -- /bin/cat "$output/..."`).
	testutil.FailErr(t, "chmod derived", os.Chmod(derivedAbs, 0o600))
	testutil.FailErr(t, "tamper derived", os.WriteFile(derivedAbs, []byte(strings.Repeat("Z", len(payload))), 0o444))
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Host.SessionOutputViews = outputviews.New(f.Database, dataDir)
	}
	rawInstalled, err := f.Call(t, t.Context(), `external -- /bin/cat "$output/`+view.RelPath+`"`)
	testutil.FailErr(t, "run installed cat on repaired view", err)
	outInstalled := decodeProgramOutcome(t, rawInstalled)
	if outInstalled.Status != 0 || outInstalled.Stdout != payload {
		t.Fatalf("installed program read: status=%d stdout=%q want %q stderr=%q", outInstalled.Status, outInstalled.Stdout, payload, outInstalled.Stderr)
	}

	// Delete derived view completely, restart manager again, and verify installed reader recovers it.
	testutil.FailErr(t, "delete derived view", os.Remove(derivedAbs))
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Host.SessionOutputViews = outputviews.New(f.Database, dataDir)
	}
	rawAfterDelete, err := f.Call(t, t.Context(), `external -- /bin/cat "$output/`+view.RelPath+`"`)
	testutil.FailErr(t, "run installed cat after delete", err)
	outAfterDelete := decodeProgramOutcome(t, rawAfterDelete)
	if outAfterDelete.Status != 0 || outAfterDelete.Stdout != payload {
		t.Fatalf("installed program read after delete: status=%d stdout=%q want %q stderr=%q", outAfterDelete.Status, outAfterDelete.Stdout, payload, outAfterDelete.Stderr)
	}
}

// TestOutputViewsA6ActualPythonGuestBothCallersAfterRestart verifies actual
// Portable Python guest recovery through BOTH direct `python` and embedded
// `command` (`pytest`), plus fail-closed @output withholding on repair failure.
func TestOutputViewsA6ActualPythonGuestBothCallersAfterRestart(t *testing.T) {
	image, imgErr := portablepython.DiscoverImageDir()
	if imgErr != nil && os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" && os.Getenv(portablepython.EnvImageDir) == "" {
		t.Skip("staged portable Python image unavailable (set PW_REQUIRE_NATIVE_QUAL=1 to require)")
	}
	testutil.FailErr(t, "discover Python runtime", imgErr)

	svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "create Python service", err)
	t.Cleanup(func() { testutil.FailErr(t, "close Python service", svc.Close(t.Context())) })

	f := programtest.New(t, programtest.Options{})
	dataDir := t.TempDir()
	payload := "{\n  \"status\": \"recovered-python-a6\",\n  \"count\": 42\n}\n"
	view, derivedAbs := publishA6TestView(t, f, dataDir, "a6-python-1", payload)

	runner := &portablePythonRunner{boundary: f.Boundary}
	services := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Runner: hostcmd.NewRunner(), Boundary: f.Boundary, Programs: f.Runtime}}
	services.SetPortablePython(svc)
	services.setProgramExecutor(f.Runtime.Executor)
	f.Runtime.PortablePython = runner

	// 1. Direct `python` caller after deleting derived view and restarting manager.
	testutil.FailErr(t, "delete derived before direct python", os.Remove(derivedAbs))
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Host.SessionOutputViews = outputviews.New(f.Database, dataDir)
	}
	pyCode := `import json, os; d = json.load(open(os.path.join(os.environ["output"], "` + view.RelPath + `"))); print(d["status"], d["count"])`
	rawPy, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": pyCode}, runner.Run)
	testutil.FailErr(t, "run direct Portable Python guest on repaired view", err)
	var pyOut portablepython.ToolResponse
	testutil.FailErr(t, "decode direct Python guest result", json.Unmarshal([]byte(rawPy), &pyOut))
	if strings.TrimSpace(pyOut.Stdout) != "recovered-python-a6 42" {
		t.Fatalf("direct python guest stdout=%q stderr=%q want %q", pyOut.Stdout, pyOut.Stderr, "recovered-python-a6 42")
	}

	// 2. Embedded Python via `command` (`pytest`) after tampering derived view and restarting manager.
	testutil.FailErr(t, "chmod derived", os.Chmod(derivedAbs, 0o600))
	testutil.FailErr(t, "tamper derived before embedded python", os.WriteFile(derivedAbs, []byte(strings.Repeat("Q", len(payload))), 0o444))
	probe := `import json, os

def test_read_repaired_output_view():
    path = os.path.join(os.environ["output"], "` + view.RelPath + `")
    data = json.load(open(path))
    assert data["status"] == "recovered-python-a6"
    assert data["count"] == 42
`
	testutil.FailErr(t, "seed pytest output view probe", os.WriteFile(filepath.Join(f.Dir, "test_output_view_a6.py"), []byte(probe), 0o600))
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Host.SessionOutputViews = outputviews.New(f.Database, dataDir)
	}
	rawCmdPy, err := f.Call(t, t.Context(), "pytest -s -q test_output_view_a6.py")
	testutil.FailErr(t, "run embedded Python (pytest) via command", err)
	outCmdPy := decodeProgramOutcome(t, rawCmdPy)
	if outCmdPy.Status != 0 || !strings.Contains(outCmdPy.Stdout, "1 passed") {
		t.Fatalf("embedded python (pytest) status=%d stdout=%q stderr=%q", outCmdPy.Status, outCmdPy.Stdout, outCmdPy.Stderr)
	}

	// 3. When EnsureSessionViews fails, actual Portable Python guest cannot see
	// stale/unverified output while unaffected workspace file reads still succeed.
	testutil.FailErr(t, "write workspace file", os.WriteFile(filepath.Join(f.Dir, "ok.txt"), []byte("workspace-ok"), 0o600))
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Host.SessionOutputViews = failingOutputViewRepairer{err: errors.New("repair failure")}
	}
	pyFailCheck := `import os; print("has_output=" + str("output" in os.environ)); print("ws=" + open("ok.txt").read().strip())`
	rawPyFail, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": pyFailCheck}, runner.Run)
	testutil.FailErr(t, "run Portable Python guest with withheld @output", err)
	var pyFailOut portablepython.ToolResponse
	testutil.FailErr(t, "decode Python fail-closed result", json.Unmarshal([]byte(rawPyFail), &pyFailOut))
	if !strings.Contains(pyFailOut.Stdout, "has_output=False") || !strings.Contains(pyFailOut.Stdout, "ws=workspace-ok") {
		t.Fatalf("expected withheld @output and preserved workspace read, got stdout=%q stderr=%q", pyFailOut.Stdout, pyFailOut.Stderr)
	}
}
