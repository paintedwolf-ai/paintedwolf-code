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
	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonhttp"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type failingOutputViewRepairer struct {
	err   error
	calls *int
}

func (f failingOutputViewRepairer) VerifyAndRepairView(context.Context, string, string, string) error {
	return f.err
}

func (f failingOutputViewRepairer) HoldSessionFiles(context.Context, string, string) (func(), error) {
	return func() {}, f.err
}

func (f failingOutputViewRepairer) EnsureSessionViews(context.Context, string, string) error {
	if f.calls != nil {
		*f.calls++
	}
	return f.err
}

func publishA6TestView(t *testing.T, f *programtest.Fixture, dataDir, occurrenceKey, payload string) (outputviews.View, string) {
	t.Helper()
	return publishTestView(t, f, outputviews.New(f.Database, dataDir, outputviews.DefaultMaxSessionOutputBytes), dataDir, occurrenceKey, payload)
}

func publishTestView(t *testing.T, f *programtest.Fixture, mgr *outputviews.Manager, dataDir, occurrenceKey, payload string) (outputviews.View, string) {
	t.Helper()
	projectID := testdbseed.DefaultProjectID
	hostDir, err := project.EnsureHostDataDir(dataDir, projectID)
	testutil.FailErr(t, "ensure host data dir", err)
	blobRel := tooloutput.ToolOutputSpillRelPath(payload)
	_, err = (blobstore.Store{Root: hostDir}).PutAt(t.Context(), blobRel, strings.NewReader(payload), bytebound.Materialization(64<<20))
	testutil.FailErr(t, "store retained blob", err)
	sum := sha256.Sum256([]byte(payload))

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

func pythonViewPath(t *testing.T, view outputviews.View) string {
	t.Helper()
	path, ok := toolreach.PythonPath(view.OutputPath)
	if !ok {
		t.Fatalf("output view %q has no Python path", view.OutputPath)
	}
	return path.String()
}

func TestOutputViewsWithholdPythonMountOnRepairFailure(t *testing.T) {
	workspace := t.TempDir()
	outputDir := t.TempDir()
	stale := filepath.Join(outputDir, "results", "stale-1", "body.txt")
	testutil.FailErr(t, "mkdir stale", os.MkdirAll(filepath.Dir(stale), 0o700))
	testutil.FailErr(t, "write stale", os.WriteFile(stale, []byte("STALE_UNVERIFIED"), 0o444))

	calls := 0
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "s-fail", ProjectID: "p-fail", Agent: "coordinator"},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "primary", Label: "repo", Path: workspace}},
			ActiveRootID: "primary",
		},
		Host: tools.InvocationHost{
			SessionOutputDir:   outputDir,
			SessionOutputViews: failingOutputViewRepairer{err: errors.New("repair db offline"), calls: &calls},
		},
	}
	pyReq, layout, _ := buildPortablePythonRequest(t.Context(), nil, pythonhttp.HTTPAuthority{}, nil, tc, "python", false)
	if layout.SessionOutputDir != "" {
		t.Fatal("expected no output folder on EnsureSessionViews failure")
	}
	if calls != 1 {
		t.Fatalf("expected EnsureSessionViews called exactly once, got %d", calls)
	}
	for _, root := range pyReq.Roots {
		if root.ID == projectroot.VirtualOutputLabel {
			t.Fatalf("expected @output root to be withheld on EnsureSessionViews failure, got %+v", pyReq.Roots)
		}
	}
	folderEnv := layout.FolderEnv()
	if _, exposed := folderEnv[projectroot.VirtualOutputLabel]; exposed {
		t.Fatalf("expected output env var to be withheld on EnsureSessionViews failure, got %+v", folderEnv)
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
// It dispatches an actual admitted external reader (`external -- /bin/cat`)
// through production command dispatch after tamper/deletion and restart, and
// verifies truthful failure when repair is unavailable.
func TestOutputViewsA6ActualInstalledReaderAfterRestart(t *testing.T) {
	f := newComposedProgramFixture(t)
	dataDir := t.TempDir()
	payload := "{\n  \"status\": \"recovered-installed-a6\",\n  \"count\": 7\n}\n"
	view, derivedAbs := publishA6TestView(t, f, dataDir, "a6-installed-1", payload)

	// 1. Same-length tamper on derived view, restart manager, dispatch an actual
	// admitted external reader (`external -- /bin/cat "$output/..."`).
	testutil.FailErr(t, "chmod derived", os.Chmod(derivedAbs, 0o600))
	testutil.FailErr(t, "tamper derived", os.WriteFile(derivedAbs, []byte(strings.Repeat("Z", len(payload))), 0o444))
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Host.SessionOutputViews = outputviews.New(f.Database, dataDir, outputviews.DefaultMaxSessionOutputBytes)
	}
	rawExtTamper, err := f.Call(t, t.Context(), `external -- /bin/cat "$output/`+view.RelPath+`"`)
	testutil.FailErr(t, "run external /bin/cat on tampered view after restart", err)
	outExtTamper := decodeProgramOutcome(t, rawExtTamper)
	if outExtTamper.Refusal != nil || outExtTamper.Status != 0 || outExtTamper.Stdout != payload {
		t.Fatalf("external /bin/cat after tamper: status=%d refusal=%+v stdout=%q want %q stderr=%q", outExtTamper.Status, outExtTamper.Refusal, outExtTamper.Stdout, payload, outExtTamper.Stderr)
	}

	// 2. Delete derived view completely, restart manager again, and dispatch
	// `external -- /bin/cat "$output/..."` through production external dispatch.
	testutil.FailErr(t, "delete derived view", os.Remove(derivedAbs))
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Host.SessionOutputViews = outputviews.New(f.Database, dataDir, outputviews.DefaultMaxSessionOutputBytes)
	}
	rawExtDelete, err := f.Call(t, t.Context(), `external -- /bin/cat "$output/`+view.RelPath+`"`)
	testutil.FailErr(t, "run external /bin/cat on deleted view after restart", err)
	outExtDelete := decodeProgramOutcome(t, rawExtDelete)
	if outExtDelete.Refusal != nil || outExtDelete.Status != 0 || outExtDelete.Stdout != payload {
		t.Fatalf("external /bin/cat after delete: status=%d refusal=%+v stdout=%q want %q stderr=%q", outExtDelete.Status, outExtDelete.Refusal, outExtDelete.Stdout, payload, outExtDelete.Stderr)
	}

	// 3. When repair is unavailable, external reader dispatch fails truthfully
	// with the injected repair error and does not expose stale/tampered bytes.
	testutil.FailErr(t, "chmod derived for stale check", os.Chmod(derivedAbs, 0o600))
	testutil.FailErr(t, "tamper derived for refusal check", os.WriteFile(derivedAbs, []byte(strings.Repeat("X", len(payload))), 0o444))
	injectedErr := errors.New("installed-reader-repair-unavailable")
	failCalls := 0
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Host.SessionOutputViews = failingOutputViewRepairer{err: injectedErr, calls: &failCalls}
	}
	if _, err := f.Call(t, t.Context(), `external -- /bin/cat "$output/`+view.RelPath+`"`); !errors.Is(err, injectedErr) {
		t.Fatalf("external /bin/cat repair failure = %v, want %v", err, injectedErr)
	}
	if failCalls != 1 {
		t.Fatalf("external /bin/cat repair failure called EnsureSessionViews %d times, want 1", failCalls)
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
		tc.Host.SessionOutputViews = outputviews.New(f.Database, dataDir, outputviews.DefaultMaxSessionOutputBytes)
	}
	pyCode := `import json, os; d = json.load(open(` + pythonViewPath(t, view) + `)); print(d["status"], d["count"])`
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
    open("pytest_executed.flag", "w").write("ran")
    path = ` + pythonViewPath(t, view) + `
    data = json.load(open(path))
    assert data["status"] == "recovered-python-a6"
    assert data["count"] == 42
`
	testutil.FailErr(t, "seed pytest output view probe", os.WriteFile(filepath.Join(f.Dir, "test_output_view_a6.py"), []byte(probe), 0o600))
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Host.SessionOutputViews = outputviews.New(f.Database, dataDir, outputviews.DefaultMaxSessionOutputBytes)
	}
	rawCmdPy, err := f.Call(t, t.Context(), `output="$output" pytest -s -q test_output_view_a6.py`)
	testutil.FailErr(t, "run embedded Python (pytest) via command", err)
	outCmdPy := decodeProgramOutcome(t, rawCmdPy)
	if outCmdPy.Status != 0 || !strings.Contains(outCmdPy.Stdout, "1 passed") {
		t.Fatalf("embedded python (pytest) status=%d stdout=%q stderr=%q", outCmdPy.Status, outCmdPy.Stdout, outCmdPy.Stderr)
	}
	sentinelPath := filepath.Join(f.Dir, "pytest_executed.flag")
	if _, err := os.Stat(sentinelPath); err != nil {
		t.Fatalf("expected positive pytest probe to create sentinel: %v", err)
	}
	testutil.FailErr(t, "remove sentinel before refusal check", os.Remove(sentinelPath))

	// 3. When EnsureSessionViews fails, actual Portable Python guest (both direct
	// and embedded command/pytest with pre-populated output env) cannot see
	// stale/unverified output (neither env nor the output mount)
	// while unaffected workspace file reads still succeed, and EnsureSessionViews
	// is invoked exactly once per launch.
	testutil.FailErr(t, "write workspace file", os.WriteFile(filepath.Join(f.Dir, "ok.txt"), []byte("workspace-ok"), 0o600))
	injectedErr := errors.New("python-output-repair-failure")
	directCalls := 0
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Host.SessionOutputViews = failingOutputViewRepairer{err: injectedErr, calls: &directCalls}
	}
	pyFailCheck := `import os
print("has_output=" + str("output" in os.environ))
print("mount_exists=" + str(os.path.exists(` + hostsyntax.PythonString(f.OutputDir).String() + `)))
print("file_exists=" + str(os.path.exists(` + hostsyntax.PythonString(filepath.Join(f.OutputDir, view.RelPath)).String() + `)))
print("ws=" + open("ok.txt").read().strip())`
	rawPyFail, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": pyFailCheck}, runner.Run)
	testutil.FailErr(t, "run direct Portable Python guest with withheld @output", err)
	var pyFailOut portablepython.ToolResponse
	testutil.FailErr(t, "decode direct Python fail-closed result", json.Unmarshal([]byte(rawPyFail), &pyFailOut))
	if !strings.Contains(pyFailOut.Stdout, "has_output=False") ||
		!strings.Contains(pyFailOut.Stdout, "mount_exists=False") ||
		!strings.Contains(pyFailOut.Stdout, "file_exists=False") ||
		!strings.Contains(pyFailOut.Stdout, "ws=workspace-ok") {
		t.Fatalf("expected withheld @output mount/env and preserved workspace read, got stdout=%q stderr=%q", pyFailOut.Stdout, pyFailOut.Stderr)
	}
	if directCalls != 1 {
		t.Fatalf("direct Python invoked EnsureSessionViews %d times, want 1", directCalls)
	}

	// Command entry fails closed with the exact injected repair error on the
	// SAME valid probe (`test_output_view_a6.py`), and the guest never executes.
	embeddedCalls := 0
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Host.SessionOutputViews = failingOutputViewRepairer{err: injectedErr, calls: &embeddedCalls}
	}
	if _, err := f.Call(t, t.Context(), "output="+hostsyntax.ShellWord(f.OutputDir).String()+" pytest -s -q test_output_view_a6.py"); !errors.Is(err, injectedErr) {
		t.Fatalf("command pre-launch EnsureSessionViews failure = %v, want %v", err, injectedErr)
	}
	if embeddedCalls != 1 {
		t.Fatalf("command pre-launch invoked EnsureSessionViews %d times, want 1", embeddedCalls)
	}
	if _, err := os.Stat(sentinelPath); !os.IsNotExist(err) {
		t.Fatalf("guest executed despite EnsureSessionViews refusal (sentinel stat err=%v)", err)
	}
	// Direct runner.ExecuteCommand with pre-populated env["output"] withholds the
	// @output mount itself (verified by guest path probe) and strips output from
	// env while preserving other env vars and unaffected workspace reads,
	// invoking EnsureSessionViews exactly once.
	directEmbedCalls := 0
	embedTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: f.Session, ProjectID: testdbseed.DefaultProjectID, Agent: "fixture"},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "r1", Label: "root", Path: f.Dir, IsPrimary: true}},
			ActiveRootID: "r1",
		},
		Host: tools.InvocationHost{
			SessionScratchDir:  f.ScratchDir,
			SessionOutputDir:   f.OutputDir,
			SessionOutputViews: failingOutputViewRepairer{err: injectedErr, calls: &directEmbedCalls},
		},
	}
	embedResp, err := runner.ExecuteCommand(t.Context(), command.PythonExecutionRequest{
		ToolCtx: embedTC,
		Mode:    "code",
		Code: `import os
print("has_output=" + str("output" in os.environ))
print("mount_exists=" + str(os.path.exists(` + hostsyntax.PythonString(f.OutputDir).String() + `)))
print("file_exists=" + str(os.path.exists(` + hostsyntax.PythonString(filepath.Join(f.OutputDir, view.RelPath)).String() + `)))
print("keep=" + os.environ.get("KEEP", ""))
print("ws=" + open("ok.txt").read().strip())`,
		CWD:    "",
		Env:    map[string]string{"output": f.OutputDir, "KEEP": "yes"},
		RootID: "r1",
	})
	testutil.FailErr(t, "run direct ExecuteCommand with pre-populated output env", err)
	if !strings.Contains(embedResp.Stdout, "has_output=False") ||
		!strings.Contains(embedResp.Stdout, "mount_exists=False") ||
		!strings.Contains(embedResp.Stdout, "file_exists=False") ||
		!strings.Contains(embedResp.Stdout, "keep=yes") ||
		!strings.Contains(embedResp.Stdout, "ws=workspace-ok") {
		t.Fatalf("ExecuteCommand leaked @output mount/env or broke workspace read: stdout=%q stderr=%q", embedResp.Stdout, embedResp.Stderr)
	}
	if directEmbedCalls != 1 {
		t.Fatalf("ExecuteCommand invoked EnsureSessionViews %d times, want 1", directEmbedCalls)
	}
}

// Before a command runs, every stream file holds what its program printed. A
// healthy file stays as it is.
func TestCommandOutputFilesHoldWhatWasPrinted(t *testing.T) {
	f := newOutputDeliveryFixture(t)
	raw, err := f.Call(t, t.Context(), `printf 'alpha-stdout\n'; printf 'beta-stderr\n' >&2`)
	testutil.FailErr(t, "run a command that prints to both streams", err)
	out := decodeProgramOutcome(t, raw)
	if out.Status != 0 || out.ProgramID == "" {
		t.Fatalf("unexpected command outcome: %+v", out)
	}
	const printed = "alpha-stdout\n"
	stdout := filepath.Join(f.OutputDir, out.ProgramID+".stdout")
	ensure := func(t *testing.T) os.FileInfo {
		t.Helper()
		testutil.FailErr(t, "ensure command views", f.Runtime.EnsureCommandOutputViews(t.Context(), f.Session, f.OutputDir))
		body, err := os.ReadFile(stdout)
		testutil.FailErr(t, "read stdout file", err)
		info, err := os.Lstat(stdout)
		testutil.FailErr(t, "stat stdout file", err)
		if string(body) != printed || !info.Mode().IsRegular() || info.Mode().Perm() != 0o444 {
			t.Fatalf("stdout file = %q with mode %v", body, info.Mode())
		}
		return info
	}
	healthy := ensure(t)
	if !os.SameFile(healthy, ensure(t)) {
		t.Fatal("a healthy file was written again")
	}
	same := strings.Repeat("X", len(printed))
	for name, damage := range map[string]func(*testing.T){
		"missing": func(t *testing.T) { testutil.FailErr(t, "remove", os.Remove(stdout)) },
		"overwritten with its old size and time": func(t *testing.T) {
			before, err := os.Lstat(stdout)
			testutil.FailErr(t, "stat before", err)
			testutil.FailErr(t, "open for writing", os.Chmod(stdout, 0o600))
			testutil.FailErr(t, "overwrite", os.WriteFile(stdout, []byte(same), 0o600))
			testutil.FailErr(t, "restore the time", os.Chtimes(stdout, before.ModTime(), before.ModTime()))
			testutil.FailErr(t, "restore the mode", os.Chmod(stdout, 0o444))
		},
		"replaced": func(t *testing.T) {
			next := filepath.Join(f.OutputDir, "replaced.tmp")
			testutil.FailErr(t, "write a replacement", os.WriteFile(next, []byte(same), 0o444))
			testutil.FailErr(t, "swap it in", os.Rename(next, stdout))
		},
		"a link to the same bytes": func(t *testing.T) {
			testutil.FailErr(t, "write a decoy", os.WriteFile(filepath.Join(f.OutputDir, "decoy.txt"), []byte(printed), 0o444))
			testutil.FailErr(t, "remove", os.Remove(stdout))
			testutil.FailErr(t, "link", os.Symlink("decoy.txt", stdout))
		},
	} {
		t.Run(name, func(t *testing.T) {
			damage(t)
			ensure(t)
			ensure(t)
		})
	}
}

// TestOutputViewsA6SameSessionOutputAuthorityRemoval verifies that revoking
// output authority on the same session blocks native reads and withholds the
// Portable Python @output mount/env (both direct and embedded) while keeping
// the backing blob, derived file, and @scratch intact and usable.
func TestOutputViewsA6SameSessionOutputAuthorityRemoval(t *testing.T) {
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
	payload := "{\n  \"status\": \"authority-check-a6\",\n  \"count\": 9\n}\n"
	view, derivedAbs := publishA6TestView(t, f, dataDir, "a6-auth-1", payload)
	testutil.FailErr(t, "seed scratch note", os.WriteFile(filepath.Join(f.ScratchDir, "note.txt"), []byte("scratch-intact"), 0o600))

	runner := &portablePythonRunner{boundary: f.Boundary}
	services := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Runner: hostcmd.NewRunner(), Boundary: f.Boundary, Programs: f.Runtime}}
	services.SetPortablePython(svc)
	services.setProgramExecutor(f.Runtime.Executor)
	f.Runtime.PortablePython = runner

	mkTC := func(withOutput bool) tools.ToolContext {
		outDir := ""
		if withOutput {
			outDir = f.OutputDir
		}
		return tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: f.Session, ProjectID: testdbseed.DefaultProjectID, Agent: "fixture"},
			Source: tools.InvocationSource{
				Roots:        []projectroot.RootRef{{ID: "r1", Label: "root", Path: f.Dir, IsPrimary: true}},
				ActiveRootID: "r1",
			},
			Host: tools.InvocationHost{
				SessionScratchDir:  f.ScratchDir,
				SessionOutputDir:   outDir,
				SessionOutputViews: outputviews.New(f.Database, dataDir, outputviews.DefaultMaxSessionOutputBytes),
			},
		}
	}

	// Phase 1: Output authority present -> native resolve and Python guests read
	// both @output and @scratch cleanly.
	if _, err := projectpaths.ResolveRead(t.Context(), nil, mkTC(true), view.OutputPath); err != nil {
		t.Fatalf("native ResolveRead with output authority failed: %v", err)
	}
	okCode := `import json, os
d = json.load(open(` + pythonViewPath(t, view) + `))
print("out=" + d["status"])
print("scratch=" + open(os.path.join(os.environ["scratch"], "note.txt")).read().strip())`
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Host.SessionOutputViews = outputviews.New(f.Database, dataDir, outputviews.DefaultMaxSessionOutputBytes)
	}
	rawDirectOK, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": okCode}, runner.Run)
	testutil.FailErr(t, "direct Python with output authority", err)
	var directOK portablepython.ToolResponse
	testutil.FailErr(t, "decode direct Python ok", json.Unmarshal([]byte(rawDirectOK), &directOK))
	if !strings.Contains(directOK.Stdout, "out=authority-check-a6") || !strings.Contains(directOK.Stdout, "scratch=scratch-intact") {
		t.Fatalf("direct Python Phase 1 stdout=%q stderr=%q", directOK.Stdout, directOK.Stderr)
	}

	// Phase 2: Remove output authority on the SAME session while backing blob,
	// derived file on disk, and @scratch remain intact.
	revokedTC := mkTC(false)
	if _, err := projectpaths.ResolveRead(t.Context(), nil, revokedTC, view.OutputPath); err == nil {
		t.Fatalf("expected native ResolveRead to refuse %s after output authority removal", view.OutputPath)
	}
	if _, err := projectpaths.ResolveRead(t.Context(), nil, revokedTC, "@scratch/note.txt"); err != nil {
		t.Fatalf("expected @scratch to remain readable after output authority removal: %v", err)
	}
	probeCode := `import os
print("has_output=" + str("output" in os.environ))
print("mount_exists=" + str(os.path.exists(` + hostsyntax.PythonString(f.OutputDir).String() + `)))
print("file_exists=" + str(os.path.exists(` + hostsyntax.PythonString(filepath.Join(f.OutputDir, view.RelPath)).String() + `)))
print("scratch=" + open(os.path.join(os.environ["scratch"], "note.txt")).read().strip())`

	// Direct Python on same session with revoked output authority.
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Host.SessionOutputDir = ""
		tc.Host.SessionOutputViews = outputviews.New(f.Database, dataDir, outputviews.DefaultMaxSessionOutputBytes)
	}
	rawDirectRevoked, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": probeCode}, runner.Run)
	testutil.FailErr(t, "direct Python after output authority removal", err)
	var directRevoked portablepython.ToolResponse
	testutil.FailErr(t, "decode direct Python revoked", json.Unmarshal([]byte(rawDirectRevoked), &directRevoked))
	for _, want := range []string{"has_output=False", "mount_exists=False", "file_exists=False", "scratch=scratch-intact"} {
		if !strings.Contains(directRevoked.Stdout, want) {
			t.Fatalf("direct Python revoked missing %q: stdout=%q stderr=%q", want, directRevoked.Stdout, directRevoked.Stderr)
		}
	}

	// Embedded Python (ExecuteCommand) on same session with revoked output authority.
	embedRevoked, err := runner.ExecuteCommand(t.Context(), command.PythonExecutionRequest{
		ToolCtx: revokedTC,
		Mode:    "code",
		Code:    probeCode,
		Env:     map[string]string{"output": f.OutputDir, "scratch": f.ScratchDir},
		RootID:  "r1",
	})
	testutil.FailErr(t, "embedded ExecuteCommand after output authority removal", err)
	for _, want := range []string{"has_output=False", "mount_exists=False", "file_exists=False", "scratch=scratch-intact"} {
		if !strings.Contains(embedRevoked.Stdout, want) {
			t.Fatalf("embedded Python revoked missing %q: stdout=%q stderr=%q", want, embedRevoked.Stdout, embedRevoked.Stderr)
		}
	}
	if _, err := os.Stat(derivedAbs); err != nil {
		t.Fatalf("derived view file should remain intact on disk while authority is revoked: %v", err)
	}
}
