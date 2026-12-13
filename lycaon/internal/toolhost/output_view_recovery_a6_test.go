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
	// Unaffected workspace root remains available.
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

func TestOutputViewsA6ActualInstalledAndPythonReadersAfterRestart(t *testing.T) {
	f := programtest.New(t, programtest.Options{})
	dataDir := t.TempDir()
	projectID := testdbseed.DefaultProjectID
	payload := "{\n  \"status\": \"recovered-a6\",\n  \"count\": 42\n}\n"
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
		OccurrenceKey:  "a6-readers-1",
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
	derivedAbs := filepath.Join(f.OutputDir, filepath.FromSlash(view.RelPath))

	// 1. Delete + tamper derived view, simulate restart with fresh manager, and
	// read through an actual admitted installed program (`external -- /bin/cat "$output/..."`).
	testutil.FailErr(t, "chmod derived", os.Chmod(derivedAbs, 0o600))
	testutil.FailErr(t, "tamper derived", os.WriteFile(derivedAbs, []byte(strings.Repeat("Z", len(payload))), 0o444))
	restarted := outputviews.New(f.Database, dataDir)
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Host.SessionOutputViews = restarted
	}
	rawInstalled, err := f.Call(t, t.Context(), `external -- /bin/cat "$output/`+view.RelPath+`"`)
	testutil.FailErr(t, "run installed cat on repaired view", err)
	outInstalled := decodeProgramOutcome(t, rawInstalled)
	if outInstalled.Status != 0 || outInstalled.Stdout != payload {
		t.Fatalf("installed program read: status=%d stdout=%q want %q stderr=%q", outInstalled.Status, outInstalled.Stdout, payload, outInstalled.Stderr)
	}

	// 2. Delete derived view, simulate another restart, and read through an
	// actual Portable Python guest using os.environ["output"].
	image, imgErr := portablepython.DiscoverImageDir()
	if imgErr != nil && os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" && os.Getenv(portablepython.EnvImageDir) == "" {
		t.Skip("staged portable Python image unavailable")
	}
	testutil.FailErr(t, "discover Python runtime", imgErr)
	svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "create Python service", err)
	t.Cleanup(func() { testutil.FailErr(t, "close Python service", svc.Close(t.Context())) })

	runner := &portablePythonRunner{boundary: f.Boundary}
	services := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Runner: hostcmd.NewRunner(), Boundary: f.Boundary, Programs: f.Runtime}}
	services.SetPortablePython(svc)
	services.setProgramExecutor(f.Runtime.Executor)

	testutil.FailErr(t, "delete derived before python guest", os.Remove(derivedAbs))
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Host.SessionOutputViews = outputviews.New(f.Database, dataDir)
	}
	pyCode := `import json, os; d = json.load(open(os.path.join(os.environ["output"], "` + view.RelPath + `"))); print(d["status"], d["count"])`
	rawPy, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": pyCode}, runner.Run)
	testutil.FailErr(t, "run Portable Python guest on repaired view", err)
	var pyOut portablepython.ToolResponse
	testutil.FailErr(t, "decode Python guest result", json.Unmarshal([]byte(rawPy), &pyOut))
	if strings.TrimSpace(pyOut.Stdout) != "recovered-a6 42" {
		t.Fatalf("python guest stdout=%q stderr=%q want %q", pyOut.Stdout, pyOut.Stderr, "recovered-a6 42")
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
