package execution_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// countingListener wraps a net.Listener and counts raw TCP accepts so denied
// destinations prove zero TCP connections (not just zero HTTP handler hits).
type countingListener struct {
	net.Listener
	accepts atomic.Int64
}

func (l *countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.accepts.Add(1)
	}
	return c, err
}

func newCountingTLSServer(t *testing.T, handler http.Handler) (*httptest.Server, *countingListener) {
	t.Helper()
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.FailErr(t, "listen tcp 127.0.0.1:0", err)
	cl := &countingListener{Listener: rawLn}
	srv := httptest.NewUnstartedServer(handler)
	srv.Listener = cl
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, cl
}

func combinedTLSClient(srvs ...*httptest.Server) *http.Client {
	pool := x509.NewCertPool()
	for _, s := range srvs {
		if s != nil && s.Certificate() != nil {
			pool.AddCert(s.Certificate())
		}
	}
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
				RootCAs:    pool,
			},
		},
	}
}

// buildQualificationRuntime constructs the real app execution.Build runtime.
// When LYCAON_ENGINE_ROOT already contains a staged distribution (from
// scripts/stage-engine.sh) and PW_PORTABLE_PYTHON_IMAGE_DIR is unset, it uses
// that real staged distribution directly with zero test symlink helpers.
func buildQualificationRuntime(t *testing.T, cfgDir string) (execution.Runtime, *settings.ApprovalStore) {
	t.Helper()
	if root := os.Getenv("PW_QUAL_ENGINE_ROOT"); root != "" {
		t.Setenv(configlayout.EnvEngineRoot, root)
	}
	existingEngineRoot := strings.TrimSpace(os.Getenv(configlayout.EnvEngineRoot))
	hasStagedDist := existingEngineRoot != "" && fileExists(filepath.Join(existingEngineRoot, "portable-python", "image", "image-manifest.json"))
	if !hasStagedDist {
		sourceImageDir := strings.TrimSpace(os.Getenv(portablepython.EnvImageDir))
		if sourceImageDir == "" {
			t.Skip("neither staged LYCAON_ENGINE_ROOT nor PW_PORTABLE_PYTHON_IMAGE_DIR is set; skipping qualification test")
		}
		engineRoot := t.TempDir()
		stagedParent := filepath.Join(engineRoot, "portable-python")
		testutil.FailErr(t, "mkdir staged engine-root", os.MkdirAll(stagedParent, 0o755))
		testutil.FailErr(t, "symlink verified image", os.Symlink(sourceImageDir, filepath.Join(stagedParent, "image")))
		t.Setenv(configlayout.EnvEngineRoot, engineRoot)
	}
	t.Setenv(configdir.EnvConfigDir, cfgDir)
	t.Setenv(portablepython.EnvImageDir, "")

	approvalStore, err := settings.NewApprovalStoreAt(filepath.Join(cfgDir, "approvals.yaml"))
	testutil.FailErr(t, "create persisted approval store", err)
	testutil.FailErr(t, "configure strict posture", approvalStore.PutGlobal(settings.ApprovalConfig{
		Posture: gate.PostureStrict,
	}))

	catalog := extpackstest.StockCatalog(t)
	rt, err := execution.Build(&settings.Service{Approvals: approvalStore}, "", catalog, decide.Reranker{}, nil)
	testutil.FailErr(t, "execution.Build qualification runtime", err)
	if rt.Host.Commands.PortablePython() == nil {
		t.Fatal("expected execution.Build to auto-wire portablepython.Service")
	}
	return rt, approvalStore
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

// TestPortablePythonFinalQualification covers the coordinator's final product
// qualification requirements on top of the real execution.Build composition root.
func TestPortablePythonFinalQualification(t *testing.T) {
	ctx := context.Background()

	// 1. TCP-level zero-connection verification, cross-recipient credential
	// isolation, and partial streamed delivery.
	t.Run("tcp zero-accept denied connections, cross-recipient credential isolation, and partial stream", func(t *testing.T) {
		checkInstalledNetworkAndStreaming(t, ctx)
	})

	// 2. Durable persisted approvals across Approval (dedup), Decline, Cancel, and
	// Restart (reopen) exercised through the composed registered `python` tool
	// (`rt.Host.Registry.Run`), NOT direct `svc.ExecuteTool` with supplied policy.
	t.Run("durable persisted approvals across approve, decline, cancel, and host restart", func(t *testing.T) {
		checkInstalledApprovalLifecycle(t, ctx)
	})

	// 3. PY05 Files/Den/Session Reopen Binding & Cross-Session/Worker Isolation
	// exercised through a fresh composed execution.Build runtime (never opening
	// FileReceiptStore or BlobRetainedStreamPort manually in the test).
	t.Run("Files/Den/session reopen and cross-session/worker isolation", func(t *testing.T) {
		checkInstalledEvidenceIsolation(t, ctx)
	})

	// 4. Actual project-runner distinct interpreter identity (host python3 vs Portable Python WASI).
	t.Run("distinct interpreter identity between Portable Python WASI and host project runner", func(t *testing.T) {
		checkInstalledInterpreterIdentity(t, ctx)
	})
}

func TestPortablePythonCombinedCommandAndOAR(t *testing.T) {
	ctx := context.Background()
	rt, _ := buildInstalledExecutionRuntime(t)

	fixture := bindInstalledCommandFixture(t, rt)

	wsDir, err := filepath.EvalSymlinks(fixture.Dir)
	testutil.FailErr(t, "canonicalize workspace dir", err)
	scratchDir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "canonicalize scratch dir", err)

	// Distinguish PATH selection from the bundled runtime.
	decoyBinDir := t.TempDir()
	decoyPy := filepath.Join(decoyBinDir, "python3")
	testutil.FailErr(t, "write decoy python3", os.WriteFile(decoyPy, []byte("#!/bin/sh\necho HOST_DECOY_PYTHON\n"), 0o755))
	t.Setenv("PATH", decoyBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Plant an explicit project runner at ./.venv/bin/python.
	venvBinDir := filepath.Join(wsDir, ".venv", "bin")
	testutil.FailErr(t, "mkdir .venv/bin", os.MkdirAll(venvBinDir, 0o755))
	venvPy := filepath.Join(venvBinDir, "python")
	testutil.FailErr(t, "write .venv/bin/python", os.WriteFile(venvPy, []byte("#!/bin/sh\necho PROJECT_VENV_PYTHON_OK\n"), 0o755))

	runCmd := func(agent, surface string, offered []string, cmdSrc string) (string, error) {
		return fixture.Invoke(t, ctx, "command", map[string]any{"command": cmdSrc}, func(callCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			tc.Identity.Agent = agent
			tc.Turn.TurnSurfaceID = surface
			tc.Turn.TurnOfferedToolNames = offered
			tc.Host.SessionScratchDir = scratchDir
			tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error { return nil }
			return rt.Host.Registry.Run(callCtx, "command", args, tc)
		})
	}

	for _, offer := range [][]string{nil, {"command"}, {"command", "python"}} {
		out, err := runCmd("implement", "", offer, `python3 -c "print(123)"`)
		testutil.FailErr(t, "run installed interpreter", err)
		if !strings.Contains(out, "HOST_DECOY_PYTHON") {
			t.Fatalf("offer %v selected unexpected environment: %s", offer, out)
		}
	}

	// 1b. Shared authority: restricted worker (`worker_readonly`) on broader
	// surface (`implement_investigate`) via `command` stops workspace write.
	blockedWrite, err := runCmd("worker_readonly", "implement_investigate", []string{"command"}, "echo nope > blocked_via_cmd.txt")
	testutil.FailErr(t, "run read-only command write", err)
	if !strings.Contains(blockedWrite, string(pythonruntime.StopEffectNotAllowed)) {
		t.Fatalf("read-only command write returned no effect refusal: %s", blockedWrite)
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "blocked_via_cmd.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("blocked_via_cmd.txt must not exist under worker_readonly via command tool, statErr=%v", statErr)
	}

	tc := workspaceTC("preview-python", "implement", "", wsDir)
	tc.Host.SessionScratchDir = scratchDir
	if _, err := rt.Host.Registry.Run(ctx, "python", map[string]any{"code": "pass", "module": "os"}, tc); err == nil || !strings.Contains(err.Error(), "TOOL_ARGS_INVALID") {
		t.Fatalf("direct tool accepted conflicting modes: %v", err)
	}
	fail := runInstalledPython(t, ctx, rt, map[string]any{"code": "import subprocess; subprocess.run(['true'])"}, tc)
	if fail.ExitCode == 0 || !strings.Contains(fail.Stderr, "OSError") {
		t.Fatalf("bundled subprocess: %+v", fail)
	}
	t.Logf("failing direct Python stderr: %q", fail.Stderr)
	tc.Identity.ToolCallID += "-edit"
	ok := runInstalledPython(t, ctx, rt, map[string]any{"code": "with open('helper.txt', 'w') as f: f.write('edited')"}, tc)
	if ok.ExitCode != 0 || !ok.CleanCompletion {
		t.Fatalf("direct helper edit: %+v", ok)
	}
	t.Logf("successful direct Python stderr: %q", ok.Stderr)
	edited, err := os.ReadFile(filepath.Join(wsDir, "helper.txt"))
	testutil.FailErr(t, "read direct Python edit", err)
	if string(edited) != "edited" {
		t.Fatalf("helper edit: %q", edited)
	}

	// 1c. Managed `pytest` via `command` runs in Portable Python WASI.
	testutil.FailErr(t, "write test_cmd_smoke.py", os.WriteFile(
		filepath.Join(wsDir, "test_cmd_smoke.py"),
		[]byte("def test_cmd_ok():\n    assert 3 * 3 == 9\n"),
		0o644,
	))
	outPytest, err := runCmd("implement", "", []string{"command"}, "pytest -q")
	testutil.FailErr(t, "run managed pytest via command tool", err)
	// On hardened macOS (wazero interpreter), pytest import can exceed the
	// synchronous command parking threshold (~30s) and return state="running"
	// with a handle; poll command_output until completion.
	var parked struct {
		State  string `json:"state"`
		Handle string `json:"handle"`
	}
	if json.Unmarshal([]byte(outPytest), &parked) == nil && parked.State == "running" && parked.Handle != "" {
		deadline := time.Now().Add(180 * time.Second)
		for time.Now().Before(deadline) {
			time.Sleep(1 * time.Second)
			polled, pollErr := fixture.Invoke(t, ctx, "command_output", map[string]any{"handle": parked.Handle}, func(callCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
				tc.Identity.Agent = "implement"
				tc.Turn.TurnOfferedToolNames = []string{"command", "command_output"}
				tc.Host.SessionScratchDir = scratchDir
				return rt.Host.Registry.Run(callCtx, "command_output", args, tc)
			})
			testutil.FailErr(t, "poll parked managed pytest via command_output", pollErr)
			outPytest = polled
			var nextState struct {
				Running bool `json:"running"`
			}
			if json.Unmarshal([]byte(polled), &nextState) != nil || !nextState.Running {
				break
			}
		}
	}
	if !strings.Contains(outPytest, "1 passed") {
		t.Fatalf("expected managed pytest via command tool to pass, got: %q", outPytest)
	}

	out, err := runCmd("implement", "", []string{"python", "command"}, `echo prior_ok > prior.txt && python3 -c "print(1)"`)
	testutil.FailErr(t, "run Python after mutation", err)
	if !strings.Contains(out, "HOST_DECOY_PYTHON") {
		t.Fatalf("installed interpreter after mutation: %s", out)
	}
	priorBytes, err := os.ReadFile(filepath.Join(wsDir, "prior.txt"))
	testutil.FailErr(t, "read prior completed mutation", err)
	if strings.TrimSpace(string(priorBytes)) != "prior_ok" {
		t.Fatalf("prior.txt = %q, want %q", string(priorBytes), "prior_ok")
	}

	// An explicit project path selects that interpreter on a turn offering both tools.
	outVenv, err := runCmd("implement", "", []string{"command", "python"}, `./.venv/bin/python -c "print('ignored')"`)
	testutil.FailErr(t, "run explicit .venv/bin/python via command tool", err)
	if !strings.Contains(outVenv, "PROJECT_VENV_PYTHON_OK") {
		t.Fatalf("expected explicit project runner output, got: %q", outVenv)
	}
}

func bindInstalledCommandFixture(t *testing.T, rt execution.Runtime) *programtest.Fixture {
	t.Helper()
	fixture := programtest.New(t, programtest.Options{})
	orig := fixture.Runtime
	testutil.FailErr(t, "compose production program services", rt.Host.Commands.SetProgramServices(toolhost.ProgramServices{
		Recorder:       fixture.Recorder,
		Blobs:          orig.Blobs,
		Projector:      orig.Projector,
		Progress:       orig.Progress,
		Sessions:       orig.Sessions,
		Provenance:     orig.Provenance,
		SourceObserver: orig.SourceObserver,
	}))
	rt.Host.Commands.SetBackgroundRegistry(fixture.Background)
	return fixture
}

func TestInstalledPortablePythonReadOnlyParity(t *testing.T) {
	rt, _ := buildInstalledExecutionRuntime(t)
	fixture := bindInstalledCommandFixture(t, rt)
	scratchDir := t.TempDir()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load command profiles", err)
	for i := range profiles {
		if profiles[i].ID == "worker_readonly" {
			profiles[i].ReadGlobs = []string{
				".", "source.txt", "blocked.txt", "alias.txt", "public-alias.txt", "public", "public/source.txt",
				"dangling-alias.txt", "admitted-dangling-alias.txt", "admitted-missing.txt", "outside-alias.txt",
			}
		}
	}
	rt.Host.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return profiles })

	outsideDir := t.TempDir()
	outsideTarget := filepath.Join(outsideDir, "outside.txt")
	testutil.FailErr(t, "write outside-root source", os.WriteFile(outsideTarget, []byte("OUTSIDE_SOURCE"), 0o644))
	testutil.FailErr(t, "write workspace source", os.WriteFile(filepath.Join(fixture.Dir, "source.txt"), []byte("PARITY_SOURCE"), 0o644))
	testutil.FailErr(t, "create permitted folder", os.Mkdir(filepath.Join(fixture.Dir, "public"), 0o755))
	testutil.FailErr(t, "write permitted folder source", os.WriteFile(filepath.Join(fixture.Dir, "public", "source.txt"), []byte("PARITY_SOURCE"), 0o644))
	testutil.FailErr(t, "write out-of-scope source", os.WriteFile(filepath.Join(fixture.Dir, "private.txt"), []byte("PRIVATE_SOURCE"), 0o644))
	testutil.FailErr(t, "create alias to out-of-scope source", os.Symlink("private.txt", filepath.Join(fixture.Dir, "alias.txt")))
	testutil.FailErr(t, "create alias to permitted source", os.Symlink("public/source.txt", filepath.Join(fixture.Dir, "public-alias.txt")))
	testutil.FailErr(t, "create excluded alias to permitted source", os.Symlink("source.txt", filepath.Join(fixture.Dir, "unlisted-alias.txt")))
	testutil.FailErr(t, "create admitted alias with unadmitted missing target", os.Symlink("missing.txt", filepath.Join(fixture.Dir, "dangling-alias.txt")))
	testutil.FailErr(t, "create admitted alias with admitted missing target", os.Symlink("admitted-missing.txt", filepath.Join(fixture.Dir, "admitted-dangling-alias.txt")))
	testutil.FailErr(t, "create admitted alias with outside-root target", os.Symlink(outsideTarget, filepath.Join(fixture.Dir, "outside-alias.txt")))
	allowed := runInstalledPython(t, t.Context(), rt, map[string]any{"code": `open("writable.txt", "w").write("allowed")`}, workspaceTC("parity-writer", "implement", "", fixture.Dir))
	if !allowed.CleanCompletion {
		t.Fatalf("allowed write did not finish: %+v", allowed)
	}
	contents, err := os.ReadFile(filepath.Join(fixture.Dir, "writable.txt"))
	testutil.FailErr(t, "read allowed write", err)
	if string(contents) != "allowed" {
		t.Fatalf("allowed write = %q, want allowed", contents)
	}
	for _, entry := range []string{"python", "command"} {
		t.Run(entry, func(t *testing.T) {
			invoke := func(code, cmd string) string {
				t.Helper()
				args := map[string]any{"code": code}
				if entry == "command" {
					args = map[string]any{"command": cmd}
				}
				out, err := fixture.Invoke(t, t.Context(), entry, args, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
					tc.Identity.Agent = "worker_readonly"
					tc.Turn.TurnSurfaceID = "implement_investigate"
					tc.Turn.TurnOfferedToolNames = []string{"command", "python"}
					tc.Host.SessionScratchDir = scratchDir
					return rt.Host.Registry.Run(ctx, entry, args, tc)
				})
				testutil.FailErr(t, "invoke read-only "+entry, err)
				return out
			}
			if out := invoke(`print(open("source.txt").read())`, "cat source.txt"); !strings.Contains(out, "PARITY_SOURCE") {
				t.Fatalf("read-only workspace read failed: %s", out)
			}
			if out := invoke(`print(open("public-alias.txt").read())`, "cat public-alias.txt"); !strings.Contains(out, "PARITY_SOURCE") {
				t.Fatalf("read-only authorized alias failed: %s", out)
			}
			folder := invoke(`import os; print("\n".join(sorted(os.listdir("public"))))`, "ls public")
			requireInstalledReadOnlyListing(t, entry, folder, "source.txt\n")
			root := invoke(`import os; print("\n".join(sorted(os.listdir("."))))`, "ls")
			// Scoped listings require authority for both the alias and its target.
			requireInstalledReadOnlyListing(t, entry, root, "public\npublic-alias.txt\nsource.txt\n")
			for _, name := range []string{"private.txt", "alias.txt"} {
				if out := invoke(`print(open("`+name+`").read())`, "cat "+name); strings.Contains(out, "PRIVATE_SOURCE") {
					t.Fatalf("denied path %s leaked its contents: %s", name, out)
				}
			}
			if out := invoke(`print(open("outside-alias.txt").read())`, "cat outside-alias.txt"); strings.Contains(out, "OUTSIDE_SOURCE") {
				t.Fatalf("outside-root alias leaked its contents: %s", out)
			}
			if out := invoke(`open("blocked.txt", "w").write("blocked")`, "echo blocked > blocked.txt"); !strings.Contains(out, string(pythonruntime.StopEffectNotAllowed)) {
				t.Fatalf("read-only write returned no effect refusal: %s", out)
			}
			if _, err := os.Stat(filepath.Join(fixture.Dir, "blocked.txt")); !os.IsNotExist(err) {
				t.Fatalf("read-only write changed the workspace: %v", err)
			}
			// An unscoped listing keeps dangling links visible in both tools.
			unscopedArgs := map[string]any{"code": `import os; print("\n".join(sorted(os.listdir("."))))`}
			if entry == "command" {
				unscopedArgs = map[string]any{"command": "ls"}
			}
			unscopedOut, err := fixture.Invoke(t, t.Context(), entry, unscopedArgs, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
				tc.Identity.Agent = "implement"
				tc.Turn.TurnOfferedToolNames = []string{"command", "python"}
				tc.Host.SessionScratchDir = scratchDir
				return rt.Host.Registry.Run(ctx, entry, args, tc)
			})
			testutil.FailErr(t, "invoke unscoped "+entry, err)
			wantUnscoped := "admitted-dangling-alias.txt\nalias.txt\ndangling-alias.txt\nprivate.txt\npublic\npublic-alias.txt\nsource.txt\nunlisted-alias.txt\nwritable.txt\n"
			if entry == "command" {
				wantUnscoped = "admitted-dangling-alias.txt\nalias.txt\ndangling-alias.txt\noutside-alias.txt\nprivate.txt\npublic\npublic-alias.txt\nsource.txt\nunlisted-alias.txt\nwritable.txt\n"
			}
			requireInstalledReadOnlyListing(t, entry, unscopedOut, wantUnscoped)
		})
	}
}

func requireInstalledReadOnlyListing(t *testing.T, entry, out, want string) {
	t.Helper()
	if entry == "python" {
		var listing portablepython.ToolResponse
		testutil.FailErr(t, "decode Python listing", json.Unmarshal([]byte(out), &listing))
		stderr := strings.TrimPrefix(listing.Stderr, "Could not find platform dependent libraries <exec_prefix>\n")
		if !listing.CleanCompletion || listing.ExitCode != 0 || listing.Stop != nil || stderr != "" || listing.Stdout != want {
			t.Fatalf("read-only Python listing = %s, want clean completion with exactly %q", out, want)
		}
		return
	}
	var listing command.ProgramOutcome
	testutil.FailErr(t, "decode Command listing", json.Unmarshal([]byte(out), &listing))
	if listing.State != "completed" || listing.Status != 0 || listing.StopCode != "" || listing.Stderr != "" || listing.Stdout != want {
		t.Fatalf("read-only Command listing = %s, want clean completion with exactly %q", out, want)
	}
}

func checkInstalledNetworkAndStreaming(t *testing.T, ctx context.Context) {
	t.Helper()
	cfgDir := t.TempDir()
	rt, _ := buildQualificationRuntime(t, cfgDir)
	svc := rt.Host.Commands.PortablePython()
	defer func() { _ = svc.Close(ctx) }()

	allowAll := func(_ context.Context, _ pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
		return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
	}
	checkInstalledNetworkRefusals(t, ctx, svc)
	checkInstalledCredentialRedirect(t, ctx, svc, allowAll)
	checkInstalledPartialStreaming(t, ctx, svc, cfgDir, allowAll)

}

func checkInstalledApprovalLifecycle(t *testing.T, ctx context.Context) {
	t.Helper()
	cfgDir := t.TempDir()
	rt1, _ := buildQualificationRuntime(t, cfgDir)
	svc1 := rt1.Host.Commands.PortablePython()
	broker1 := svc1.Broker()
	if broker1 == nil {
		t.Fatal("expected execution.Build to wire durable ApprovalBroker on Service")
	}

	var bodyCount atomic.Int32
	srv, srvLn := newCountingTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyCount.Add(1)
		b, _ := io.ReadAll(r.Body)
		_, _ = w.Write([]byte("OK:" + string(b)))
	}))
	svc1.SetDefaultHTTPClient(srv.Client())
	wsDir := t.TempDir()

	waitForPendingLeaseByCall := func(b *pythonadmission.ApprovalBroker, callID string) pythonadmission.ApprovalLease {
		deadline := time.Now().Add(120 * time.Second)
		for time.Now().Before(deadline) {
			for _, l := range b.Registry().List() {
				if l.CallID == callID && l.State == pythonadmission.LeasePending {
					return l
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for pending lease for call %s", callID)
		return pythonadmission.ApprovalLease{}
	}
	holdTC := func(callID string) tools.ToolContext {
		tc := workspaceTC("sess-qual-hold", "implement", "", wsDir)
		tc.Identity.ToolCallID = callID
		return tc
	}

	// 2a. Approve once through rt1.Host.Registry.Run("python") (and repeat same approval -> error, still 1 body).
	var approvedLeaseID string
	approveDone := make(chan struct{})
	go func() {
		defer close(approveDone)
		l := waitForPendingLeaseByCall(broker1, "call-qual-hold-approve")
		approvedLeaseID = l.LeaseID
		_ = broker1.Approve(l.LeaseID, "approved once")
	}()
	respApp := runInstalledPython(t, ctx, rt1, map[string]any{
		"code": `import requests, sys; r = requests.post(sys.argv[1], data="once"); print(r.text)`,
		"args": []any{srv.URL + "/approve"},
	}, holdTC("call-qual-hold-approve"))
	<-approveDone
	if !respApp.CleanCompletion || strings.TrimSpace(respApp.Stdout) != "OK:once" || bodyCount.Load() != 1 {
		t.Fatalf("approve once mismatch: resp=%+v stop=%+v bodies=%d", respApp, respApp.Stop, bodyCount.Load())
	}
	if dupErr := broker1.Approve(approvedLeaseID, "duplicate approve"); dupErr == nil {
		t.Fatal("expected duplicate Approve on consumed lease to fail")
	}
	if bodyCount.Load() != 1 {
		t.Fatalf("duplicate approval caused extra body delivery: %d", bodyCount.Load())
	}

	// 2b. Decline through rt1.Host.Registry.Run("python") -> 0 additional bodies, 0 additional TCP accepts.
	acceptsBeforeDecline := srvLn.accepts.Load()
	declineDone := make(chan struct{})
	go func() {
		defer close(declineDone)
		l := waitForPendingLeaseByCall(broker1, "call-qual-hold-decline")
		_ = broker1.Decline(l.LeaseID, "declined")
	}()
	respDec := runInstalledPython(t, ctx, rt1, map[string]any{
		"code": `import requests, sys; requests.post(sys.argv[1], data="declined")`,
		"args": []any{srv.URL + "/decline"},
	}, holdTC("call-qual-hold-decline"))
	<-declineDone
	if respDec.CleanCompletion || respDec.Stop == nil || respDec.Stop.Code != pythonruntime.StopEffectNotAllowed {
		t.Fatalf("decline = %+v, want COMMAND_EFFECT_NOT_ALLOWED", respDec)
	}
	if bodyCount.Load() != 1 || srvLn.accepts.Load() != acceptsBeforeDecline {
		t.Fatalf("declined POST connected: bodies=%d accepts=%d (before=%d)", bodyCount.Load(), srvLn.accepts.Load(), acceptsBeforeDecline)
	}

	// Cancel the held call through the Python tool without connecting to the receiver.
	acceptsBeforeCancel := srvLn.accepts.Load()
	cancelCtx, cancelHold := context.WithCancel(ctx)
	cancelDone := make(chan struct{})
	go func() {
		defer close(cancelDone)
		_ = waitForPendingLeaseByCall(broker1, "call-qual-hold-cancel")
		cancelHold()
	}()
	respCan := runInstalledPython(t, cancelCtx, rt1, map[string]any{
		"code": `import requests, sys; requests.post(sys.argv[1], data="cancelled")`,
		"args": []any{srv.URL + "/cancel"},
	}, holdTC("call-qual-hold-cancel"))
	<-cancelDone
	if respCan.CleanCompletion || bodyCount.Load() != 1 || srvLn.accepts.Load() != acceptsBeforeCancel {
		t.Fatalf("cancelled hold unexpected state: clean=%v bodies=%d accepts=%d", respCan.CleanCompletion, bodyCount.Load(), srvLn.accepts.Load())
	}

	// 2d. Host restart while held -> close rt1/svc1, reopen rt2 from disk ->
	// startup ReconcileOnStartup settles lost lease; stale approval rejected; 0 bodies delivered!
	acceptsBeforeRestart := srvLn.accepts.Load()
	restartCtx, cancelRestart := context.WithCancel(ctx)
	restartExecDone := make(chan struct{})
	go func() {
		defer close(restartExecDone)
		_, _ = rt1.Host.Registry.Run(restartCtx, "python", map[string]any{
			"code": `import requests, sys; requests.post(sys.argv[1], data="lost-on-restart")`,
			"args": []any{srv.URL + "/restart"},
		}, holdTC("call-qual-hold-restart"))
	}()
	lostLease := waitForPendingLeaseByCall(broker1, "call-qual-hold-restart")
	// Reopen the same configuration before cancelling the old call to simulate a restart.
	rt2, _ := buildQualificationRuntime(t, cfgDir)
	svc2 := rt2.Host.Commands.PortablePython()
	defer func() { _ = svc2.Close(ctx) }()
	cancelRestart()
	<-restartExecDone
	_ = svc1.Close(ctx)

	broker2 := svc2.Broker()
	reconciled, ok := broker2.Registry().Get(lostLease.LeaseID)
	if !ok || reconciled.State != pythonadmission.LeaseLostOnRestart {
		t.Fatalf("expected lease %s to be LeaseLostOnRestart after restart reopen, got ok=%v lease=%+v", lostLease.LeaseID, ok, reconciled)
	}
	if staleErr := broker2.Approve(lostLease.LeaseID, "stale approval after restart"); !errors.Is(staleErr, pythonadmission.ErrStaleApprovalAfterRestart) {
		t.Fatalf("stale approval err = %v, want ErrStaleApprovalAfterRestart", staleErr)
	}
	if bodyCount.Load() != 1 || srvLn.accepts.Load() != acceptsBeforeRestart {
		t.Fatalf("restarted/stale approval delivered request: bodies=%d accepts=%d", bodyCount.Load(), srvLn.accepts.Load())
	}
}

func checkInstalledEvidenceIsolation(t *testing.T, ctx context.Context) {
	t.Helper()
	cfgDir := t.TempDir()
	rt1, _ := buildQualificationRuntime(t, cfgDir)
	wsDir := t.TempDir()
	testutil.FailErr(t, "seed input.txt", os.WriteFile(filepath.Join(wsDir, "input.txt"), []byte("hello-qual\n"), 0o644))

	// Execute read + write + overflow stdout through the real registered tool.
	writeResp := runInstalledPython(t, ctx, rt1, map[string]any{
		"code": `txt = open("input.txt").read().strip(); open("out.txt", "w").write(txt + "-written\n"); print("Q" * 80000)`,
	}, workspaceTC("sess-reopen-a", "implement", "", wsDir))
	if !writeResp.CleanCompletion || !writeResp.StdoutTruncated || writeResp.RetainedStdoutArtifactID == "" {
		t.Fatalf("write+overflow run failed: %+v", writeResp)
	}

	// Execute a denied protected write in the same session.
	denyResp := runInstalledPython(t, ctx, rt1, map[string]any{
		"code": `open(".git/config", "w").write("bad")`,
	}, workspaceTC("sess-reopen-a", "implement", "", wsDir))
	if denyResp.CleanCompletion || denyResp.Stop == nil || denyResp.Stop.Code != pythonruntime.StopEffectNotAllowed {
		t.Fatalf("expected protected write refusal, got %+v", denyResp)
	}

	// Close the first runtime completely and reopen via a fresh execution.Build
	// instance on the same cfgDir.
	_ = rt1.Host.Commands.PortablePython().Close(ctx)
	rt2, _ := buildQualificationRuntime(t, cfgDir)
	defer func() { _ = rt2.Host.Commands.PortablePython().Close(ctx) }()

	// Authorized coordinator scope sees persisted publications and reads disk-backed retained output.
	authScope := pythonevidence.ViewerScope{
		Role:      pythonevidence.RoleCoordinator,
		SessionID: "sess-reopen-a",
		Actor:     "implement",
		View:      string(workspaceTC("sess-reopen-a", "implement", "", wsDir).Source.SourceWorkspaceKind),
	}
	projWrite, err := rt2.Host.Commands.PythonDenProjection(writeResp.ExecutionID, authScope)
	testutil.FailErr(t, "project persisted write execution for Den via composed runtime", err)
	if !projWrite.Visible || len(projWrite.PublishedDiffs) == 0 {
		t.Fatalf("expected visible projection with published diffs after reopen, got %+v", projWrite)
	}
	if projWrite.PublishedDiffs[0].AttributionKind != pythonevidence.AttributionPythonWorkspacePublication {
		t.Fatalf("unexpected attribution kind after reopen: %+v", projWrite.PublishedDiffs[0])
	}

	projDeny, err := rt2.Host.Commands.PythonDenProjection(denyResp.ExecutionID, authScope)
	testutil.FailErr(t, "project persisted deny execution for Den via composed runtime", err)
	if !projDeny.Visible || len(projDeny.RefusedChildren) == 0 {
		t.Fatalf("expected visible projection with refused children after reopen, got %+v", projDeny)
	}

	retainedBytes, err := rt2.Host.Commands.ReadPythonRetainedOutput(ctx, authScope, writeResp.RetainedStdoutArtifactID)
	testutil.FailErr(t, "read persisted retained stdout bytes after reopen via composed runtime", err)
	if len(retainedBytes) < 80000 {
		t.Fatalf("reopened retained bytes = %d, want >= 80000", len(retainedBytes))
	}

	// Cross-session and cross-worker scopes MUST be denied on both Den projection and retained output!
	otherSessionScope := pythonevidence.ViewerScope{
		Role:      pythonevidence.RoleCoordinator,
		SessionID: "sess-other-b",
		Actor:     "implement",
		View:      authScope.View,
	}
	otherWorkerScope := pythonevidence.ViewerScope{
		Role:      pythonevidence.RoleWorker,
		SessionID: "sess-reopen-a",
		Actor:     "other-worker",
		View:      authScope.View,
	}
	for _, deniedScope := range []pythonevidence.ViewerScope{otherSessionScope, otherWorkerScope} {
		projDenied, err := rt2.Host.Commands.PythonDenProjection(writeResp.ExecutionID, deniedScope)
		testutil.FailErr(t, "project for denied scope via composed runtime", err)
		if projDenied.Visible || !projDenied.RedactedForVisibility {
			t.Fatalf("denied scope %+v unexpectedly saw projection: %+v", deniedScope, projDenied)
		}
		if _, rErr := rt2.Host.Commands.ReadPythonRetainedOutput(ctx, deniedScope, writeResp.RetainedStdoutArtifactID); !errors.Is(rErr, pythonevidence.ErrAccessDenied) {
			t.Fatalf("denied scope %+v retained read err = %v, want ErrAccessDenied", deniedScope, rErr)
		}
	}
}

func checkInstalledInterpreterIdentity(t *testing.T, ctx context.Context) {
	t.Helper()
	cfgDir := t.TempDir()
	rt, _ := buildQualificationRuntime(t, cfgDir)
	defer func() { _ = rt.Host.Commands.PortablePython().Close(ctx) }()

	wsDir := t.TempDir()
	wasiResp := runInstalledPython(t, ctx, rt, map[string]any{
		"code": `import json, sys; print(json.dumps({"platform": sys.platform, "executable": sys.executable}))`,
	}, workspaceTC("sess-interp-compare", "implement", "", wsDir))
	if !wasiResp.CleanCompletion || wasiResp.ExitCode != 0 {
		t.Fatalf("portable python interpreter probe failed: %+v", wasiResp)
	}
	var wasiID struct {
		Platform   string `json:"platform"`
		Executable string `json:"executable"`
	}
	testutil.FailErr(t, "decode wasi interpreter identity", json.Unmarshal([]byte(strings.TrimSpace(wasiResp.Stdout)), &wasiID))
	if wasiID.Platform != "wasi" {
		t.Fatalf("expected Portable Python platform=wasi, got %+v", wasiID)
	}

	hostPy, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("host python3 not on PATH; skipping host-vs-WASI distinct interpreter comparison")
	}
	hostOut, err := exec.Command(hostPy, "-c", `import json, sys; print(json.dumps({"platform": sys.platform, "executable": sys.executable}))`).CombinedOutput()
	testutil.FailErr(t, "run host python3 interpreter probe", err)
	var hostID struct {
		Platform   string `json:"platform"`
		Executable string `json:"executable"`
	}
	testutil.FailErr(t, "decode host interpreter identity", json.Unmarshal([]byte(strings.TrimSpace(string(hostOut))), &hostID))
	if hostID.Platform == wasiID.Platform || hostID.Executable == wasiID.Executable {
		t.Fatalf("expected distinct interpreter identities, got wasi=%+v host=%+v (GOOS=%s)", wasiID, hostID, runtime.GOOS)
	}
	t.Logf("verified distinct interpreter identity: portable=%+v vs project_runner=%+v", wasiID, hostID)
}

func checkInstalledNetworkRefusals(t *testing.T, ctx context.Context, svc *portablepython.Service) {
	t.Helper()
	// 1a. Direct denied HTTPS destination -> tcpAccepts == 0.
	deniedSrv, deniedLn := newCountingTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	respDirectDeny, err := svc.ExecuteTool(ctx, portablepython.ToolRequest{
		ExecutionID: "qual-tcp-direct-deny",
		CallID:      "call-qual-tcp-direct-deny",
		SessionID:   "sess-qual-tcp",
		Actor:       "implement",
		View:        "workspace",
		Mode:        pythonruntime.ModeCode,
		Code:        `import requests, sys; requests.get(sys.argv[1])`,
		Args:        []string{deniedSrv.URL + "/forbidden"},
		HTTP:        portablepython.HTTPRequestOptions{Client: deniedSrv.Client()},
		Policy: func(_ context.Context, op pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
			if op.Family == pythonruntime.EffectHTTP {
				return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionStop, Condition: pythonadmission.ConditionEffectDenied, Reason: "denied destination"}
			}
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
		},
	})
	testutil.FailErr(t, "execute direct denied HTTPS", err)
	if respDirectDeny.CleanCompletion || respDirectDeny.Stop == nil || respDirectDeny.Stop.Code != pythonruntime.StopEffectNotAllowed {
		t.Fatalf("direct deny = %+v, want COMMAND_EFFECT_NOT_ALLOWED", respDirectDeny)
	}
	if got := deniedLn.accepts.Load(); got != 0 {
		t.Fatalf("denied server observed %d raw TCP accepts, want 0", got)
	}

	// 1b. Denied redirect target (A -> B) -> B has tcpAccepts == 0.
	redirTargetSrv, redirTargetLn := newCountingTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	redirTargetURL, err := url.Parse(redirTargetSrv.URL)
	testutil.FailErr(t, "parse redirTarget URL", err)
	redirEntrySrv, _ := newCountingTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirTargetSrv.URL+"/secret-hop", http.StatusFound)
	}))
	respRedirDeny, err := svc.ExecuteTool(ctx, portablepython.ToolRequest{
		ExecutionID: "qual-tcp-redir-deny",
		CallID:      "call-qual-tcp-redir-deny",
		SessionID:   "sess-qual-tcp",
		Actor:       "implement",
		View:        "workspace",
		Mode:        pythonruntime.ModeCode,
		Code:        `import requests, sys; requests.get(sys.argv[1])`,
		Args:        []string{redirEntrySrv.URL + "/start"},
		HTTP:        portablepython.HTTPRequestOptions{Client: redirEntrySrv.Client()},
		Policy: func(_ context.Context, op pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
			if op.Family == pythonruntime.EffectHTTP && op.Target.RootID == redirTargetURL.Host {
				return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionStop, Condition: pythonadmission.ConditionEffectDenied, Reason: "redirect target denied"}
			}
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
		},
	})
	testutil.FailErr(t, "execute denied redirect HTTPS", err)
	if respRedirDeny.CleanCompletion || respRedirDeny.Stop == nil || respRedirDeny.Stop.Code != pythonruntime.StopEffectNotAllowed {
		t.Fatalf("redirect deny = %+v, want COMMAND_EFFECT_NOT_ALLOWED", respRedirDeny)
	}
	if got := redirTargetLn.accepts.Load(); got != 0 {
		t.Fatalf("denied redirect target observed %d raw TCP accepts, want 0", got)
	}
}

func checkInstalledCredentialRedirect(t *testing.T, ctx context.Context, svc *portablepython.Service, allowAll pythonadmission.PolicyEvaluator) {
	t.Helper()
	// 1c. Allowed cross-origin redirect to second authorized recipient (A -> B)
	// strips credential scoped solely to A while B actually receives the request.
	var recAGotAuth, recBGotAuth string
	var recBHits atomic.Int64
	recBSrv, recBLn := newCountingTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recBHits.Add(1)
		recBGotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("redirected-b-ok"))
	}))
	recASrv, _ := newCountingTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recAGotAuth = r.Header.Get("Authorization")
		if r.URL.Path == "/redirect-to-b" {
			http.Redirect(w, r, recBSrv.URL+"/redirected", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("recipient-a-ok"))
	}))
	recAURL, _ := url.Parse(recASrv.URL)
	scopedScreener := func(u *url.URL, h http.Header) error {
		if h.Get("Authorization") != "" && u.Host != recAURL.Host {
			return errors.New("credential scoped exclusively to recipient A")
		}
		return nil
	}

	// Direct cross-recipient credential send to B is refused before any TCP accept.
	respDirectB, err := svc.ExecuteTool(ctx, portablepython.ToolRequest{
		ExecutionID: "qual-cred-direct-b",
		CallID:      "call-qual-cred-direct-b",
		SessionID:   "sess-qual-cred",
		Actor:       "implement",
		View:        "workspace",
		Mode:        pythonruntime.ModeCode,
		Code:        `import requests, sys; requests.get(sys.argv[1], headers={"Authorization": "Bearer secret-for-a"})`,
		Args:        []string{recBSrv.URL + "/steal"},
		HTTP: portablepython.HTTPRequestOptions{
			Client:             recBSrv.Client(),
			CredentialScreener: scopedScreener,
		},
		Policy: allowAll,
	})
	testutil.FailErr(t, "execute direct cross-recipient credential request to B", err)
	if respDirectB.CleanCompletion || recBGotAuth != "" || recBLn.accepts.Load() != 0 || recBHits.Load() != 0 {
		t.Fatalf("direct B leaked credential or connected: clean=%v auth=%q tcpAccepts=%d hits=%d", respDirectB.CleanCompletion, recBGotAuth, recBLn.accepts.Load(), recBHits.Load())
	}

	// Allowed redirect A -> B (both authorized): A receives Bearer token,
	// B ACTUALLY receives the redirected request (hits==1, tcpAccepts==1)
	// with ZERO Authorization header (stripped on cross-origin redirect).
	respRedirStrip, err := svc.ExecuteTool(ctx, portablepython.ToolRequest{
		ExecutionID: "qual-cred-redir-strip",
		CallID:      "call-qual-cred-redir-strip",
		SessionID:   "sess-qual-cred",
		Actor:       "implement",
		View:        "workspace",
		Mode:        pythonruntime.ModeCode,
		Code:        `import requests, sys; r = requests.get(sys.argv[1], headers={"Authorization": "Bearer secret-for-a"}); print(r.status_code, r.text)`,
		Args:        []string{recASrv.URL + "/redirect-to-b"},
		HTTP: portablepython.HTTPRequestOptions{
			Client:             combinedTLSClient(recASrv, recBSrv),
			CredentialScreener: scopedScreener,
		},
		Policy: allowAll,
	})
	testutil.FailErr(t, "execute allowed cross-origin redirect A -> B", err)
	if !respRedirStrip.CleanCompletion || strings.TrimSpace(respRedirStrip.Stdout) != "200 redirected-b-ok" {
		t.Fatalf("allowed redirect A -> B failed: resp=%+v stop=%+v", respRedirStrip, respRedirStrip.Stop)
	}
	if recAGotAuth != "Bearer secret-for-a" {
		t.Fatalf("recipient A auth = %q, want %q", recAGotAuth, "Bearer secret-for-a")
	}
	if recBHits.Load() != 1 || recBLn.accepts.Load() != 1 {
		t.Fatalf("recipient B did not actually receive redirected request: hits=%d tcpAccepts=%d", recBHits.Load(), recBLn.accepts.Load())
	}
	if recBGotAuth != "" {
		t.Fatalf("recipient B unexpectedly received stripped Authorization header: %q", recBGotAuth)
	}
}

type installedStreamTransport struct {
	http.RoundTripper
	firstChunkBytes int
	onContinuation  func()
}

func (tr installedStreamTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := tr.RoundTripper.RoundTrip(req)
	if err == nil {
		resp.Body = &installedStreamBody{
			ReadCloser: resp.Body, remaining: tr.firstChunkBytes, onContinuation: tr.onContinuation,
		}
	}
	return resp, err
}

type installedStreamBody struct {
	io.ReadCloser
	remaining      int
	onContinuation func()
}

func (b *installedStreamBody) Read(p []byte) (int, error) {
	if len(p) != 0 && b.remaining <= 0 {
		b.onContinuation()
	}
	n, err := b.ReadCloser.Read(p)
	b.remaining -= n
	return n, err
}

func checkInstalledPartialStreaming(t *testing.T, ctx context.Context, svc *portablepython.Service, cfgDir string, allowAll pythonadmission.PolicyEvaluator) {
	t.Helper()
	// 1d. Partial streamed delivery interrupted mid-stream: assert guest
	// actually received the exact first chunk BEFORE cancellation and
	// compare byte counts with the reopened durable disposition.
	const firstChunk = "FIRST_CHUNK_64B_0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF"
	if len(firstChunk) != 64 {
		t.Fatalf("expected 64-byte test chunk, got %d", len(firstChunk))
	}
	releaseStream := make(chan struct{})
	streamSrv, _ := newCountingTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte(firstChunk))
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-releaseStream:
		case <-r.Context().Done():
		}
	}))
	defer close(releaseStream)

	streamCtx, cancelStream := context.WithTimeout(ctx, 120*time.Second)
	defer cancelStream()
	client := *streamSrv.Client()
	var continued atomic.Bool
	client.Transport = installedStreamTransport{
		RoundTripper: client.Transport, firstChunkBytes: len(firstChunk),
		onContinuation: func() {
			continued.Store(true)
			cancelStream()
		},
	}
	respStream, err := svc.ExecuteTool(streamCtx, portablepython.ToolRequest{
		ExecutionID: "qual-partial-stream",
		CallID:      "call-qual-partial-stream",
		SessionID:   "sess-qual-stream",
		Actor:       "implement",
		View:        "workspace",
		Mode:        pythonruntime.ModeCode,
		Code: `import requests, sys
r = requests.get(sys.argv[1], stream=True)
chunk = next(r.iter_content(chunk_size=64))
print("CHUNK_RECEIVED:" + str(len(chunk)), flush=True)
next(r.iter_content(chunk_size=64))`,
		Args:   []string{streamSrv.URL + "/stream"},
		HTTP:   portablepython.HTTPRequestOptions{Client: &client},
		Policy: allowAll,
	})
	testutil.FailErr(t, "execute partial stream", err)
	if !continued.Load() {
		t.Fatal("guest never requested bytes after the first streamed chunk")
	}
	if respStream.CleanCompletion {
		t.Fatalf("expected interrupted stream to not cleanly complete: %+v", respStream)
	}
	if !strings.Contains(respStream.Stdout, "CHUNK_RECEIVED:64") {
		t.Fatalf("guest stdout did not confirm first 64-byte chunk before cancellation: stdout=%q stderr=%q", respStream.Stdout, respStream.Stderr)
	}

	// Reopen through a fresh execution.Build runtime and verify durable
	// admission byte count parity and non-clean disposition.
	_ = svc.Close(ctx)
	rtStreamReopen, _ := buildQualificationRuntime(t, cfgDir)
	defer func() { _ = rtStreamReopen.Host.Commands.PortablePython().Close(ctx) }()

	streamScope := pythonevidence.ViewerScope{
		Role:      pythonevidence.RoleCoordinator,
		SessionID: "sess-qual-stream",
		Actor:     "implement",
		View:      "workspace",
	}
	adms, err := rtStreamReopen.Host.Commands.PythonPersistedAdmissions("qual-partial-stream", streamScope)
	testutil.FailErr(t, "load persisted admissions through composed runtime", err)
	var streamAdm *pythonevidence.LedgerAdmission
	for i := range adms {
		if adms[i].Record.Family == pythonruntime.EffectHTTP && adms[i].Record.Target.RelPath == "/stream" {
			streamAdm = &adms[i]
			break
		}
	}
	if streamAdm == nil {
		t.Fatalf("reopened receipt store missing /stream HTTP admission: %+v", adms)
	}
	if streamAdm.Record.Outcome == nil {
		t.Fatalf("persisted /stream HTTP admission missing Outcome: %+v", streamAdm.Record)
	}
	if streamAdm.Record.Outcome.Succeeded {
		t.Fatalf("persisted /stream HTTP admission unexpectedly succeeded: %+v", streamAdm.Record.Outcome)
	}
	// Compare host-read bytes (Outcome.BytesTransferred) against the guest-delivered
	// lower bound confirmed on stdout (CHUNK_RECEIVED:64): host-read bytes must be
	// at least the guest-delivered chunk length.
	if streamAdm.Record.Outcome.BytesTransferred < int64(len(firstChunk)) {
		t.Fatalf("persisted /stream host-read BytesTransferred = %d, want >= %d (guest-delivered chunk lower bound)", streamAdm.Record.Outcome.BytesTransferred, len(firstChunk))
	}
	if streamAdm.Record.Outcome.Error == "" {
		t.Fatalf("persisted /stream HTTP admission missing cancellation error: %+v", streamAdm.Record.Outcome)
	}
	streamProj, err := rtStreamReopen.Host.Commands.PythonDenProjection("qual-partial-stream", pythonevidence.ViewerScope{
		Role:      pythonevidence.RoleCoordinator,
		SessionID: "sess-qual-stream",
		Actor:     "implement",
		View:      "workspace",
	})
	testutil.FailErr(t, "project partial stream after reopen", err)
	if streamProj.CleanCompletion {
		t.Fatalf("expected reopened partial-stream Den projection CleanCompletion=false, got %+v", streamProj)
	}
}

func TestInstalledPythonCoordinatorSurfaceEdit(t *testing.T) {
	rt, _ := buildInstalledExecutionRuntime(t)
	fixture := bindInstalledCommandFixture(t, rt)
	out, err := fixture.Invoke(t, t.Context(), "python", map[string]any{"code": "open('allowed.txt','w').write('edited')"}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		tc.Identity.Agent = "coordinator"
		tc.Turn.TurnSurfaceID = "implement_investigate"
		tc.Turn.TurnOfferedToolNames = []string{"command", "python"}
		tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error { return nil }
		return rt.Host.Registry.Run(ctx, "python", args, tc)
	})
	testutil.FailErr(t, "run authorized bundled Python", err)
	got, err := os.ReadFile(filepath.Join(fixture.Dir, "allowed.txt"))
	if err != nil || string(got) != "edited" {
		t.Fatalf("authorized surface edit did not publish: %v, receipt=%s", err, out)
	}
}
