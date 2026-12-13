package command_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func callCommandArgs(t *testing.T, f *programFixture, ctx context.Context, args map[string]any) (string, error) {
	t.Helper()
	return f.Invoke(t, ctx, "command", args, func(ctx context.Context, a map[string]any, tc tools.ToolContext) (string, error) {
		return f.Runtime.Run(ctx, "command", a, tc)
	})
}

func TestExternalSpawnUsesOnlyAdmittedWriteRoots(t *testing.T) {
	requireAppliedBoundary(t)
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX_NETWORK", "deny")
	account, err := user.LookupId(strconv.Itoa(os.Getuid()))
	testutil.FailErr(t, "find home", err)
	outside, err := os.MkdirTemp(account.HomeDir, ".paintedwolf-grant-") //nolint:usetesting // Must lie outside default temporary write roots.
	testutil.FailErr(t, "create outside directory", err)
	t.Cleanup(func() { _ = os.RemoveAll(outside) })
	approved := filepath.Join(outside, "approved")
	testutil.FailErr(t, "create approved directory", os.Mkdir(approved, 0700))
	f := newProgramFixture(t)
	granted := true
	f.Runtime.Executor.Boundary.SetSessionWriteRootOverlay(func(context.Context, string, string) []string {
		if granted {
			return []string{approved}
		}
		return nil
	})
	for _, tc := range []struct {
		path    string
		allowed bool
	}{
		{filepath.Join(approved, "result"), true},
		{filepath.Join(outside, "unapproved"), false},
	} {
		out, err := f.call(t, t.Context(), "external -- /bin/sh -c 'printf ok > \"$1\"' sh "+strconv.Quote(tc.path))
		testutil.FailErr(t, "execute write", err)
		if got := decodeOutcome(t, out); (got.Status == 0) != tc.allowed {
			t.Fatalf("write %s allowed=%v: %+v", tc.path, tc.allowed, got)
		}
		data, err := os.ReadFile(tc.path)
		if tc.allowed && (err != nil || string(data) != "ok") || !tc.allowed && !os.IsNotExist(err) {
			t.Fatalf("write effect %s: %q, %v", tc.path, data, err)
		}
	}
	granted = false
	out, err := f.call(t, t.Context(), "external -- /bin/sh -c 'printf changed > \"$1\"' sh "+strconv.Quote(filepath.Join(approved, "result")))
	testutil.FailErr(t, "execute without grant", err)
	if decodeOutcome(t, out).Status == 0 {
		t.Fatal("grant escaped its admitted invocation")
	}
	data, err := os.ReadFile(filepath.Join(approved, "result"))
	if err != nil || string(data) != "ok" {
		t.Fatalf("ungranted invocation changed file: %q, %v", data, err)
	}
}

type countingStubPythonRunner struct {
	calls atomic.Int64
}

func (c *countingStubPythonRunner) ExecuteCommand(_ context.Context, _ command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
	c.calls.Add(1)
	return command.PythonExecutionResponse{
		ExitCode: 0,
		Stdout:   "ok:bundled\n",
	}, nil
}

func writeCountingFakePython(t *testing.T, scriptPath, countFile, output string) {
	t.Helper()
	body := "#!/bin/sh\necho x >> " + strconv.Quote(countFile) + "\nprintf '%s\\n' " + strconv.Quote(output) + "\n"
	testutil.FailErr(t, "write fake python", os.WriteFile(scriptPath, []byte(body), 0o755))
}

func countLinesFile(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	testutil.FailErr(t, "read count file", err)
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
}

func TestPythonVersionSingleLookupResolverCount(t *testing.T) {
	t.Run("auto active venv resolves and launches once", func(t *testing.T) {
		f := newProgramFixture(t)
		baseDir := t.TempDir()
		countFile := filepath.Join(f.Dir, "venv_launches.txt")
		realPy := filepath.Join(baseDir, "real-python3")
		writeCountingFakePython(t, realPy, countFile, "Python 3.13.99")

		venvRoot := filepath.Join(baseDir, ".venv")
		venvBin := filepath.Join(venvRoot, "bin")
		testutil.FailErr(t, "mkdir venv bin", os.MkdirAll(venvBin, 0o755))
		venvPy := filepath.Join(venvBin, "python3")
		testutil.FailErr(t, "symlink venv python3", os.Symlink(realPy, venvPy))

		t.Setenv("VIRTUAL_ENV", venvRoot)
		t.Setenv("PATH", venvBin+string(os.PathListSeparator)+os.Getenv("PATH"))

		var lookups atomic.Int64
		f.Runtime.PythonLaunchLookup = func(name string, opts lycexec.ExecOpts) (string, error) {
			lookups.Add(1)
			return lycexec.LaunchLookup(name, opts)
		}

		raw, err := f.call(t, t.Context(), "python3 --version")
		testutil.FailErr(t, "run active venv version", err)
		outcome := decodeOutcome(t, raw)
		if outcome.Status != 0 {
			t.Fatalf("status=%d stderr=%q", outcome.Status, outcome.Stderr)
		}
		if strings.TrimSpace(outcome.Stdout) != "Python 3.13.99" {
			t.Fatalf("stdout=%q want %q", outcome.Stdout, "Python 3.13.99")
		}
		if got := lookups.Load(); got != 1 {
			t.Fatalf("resolver lookup count = %d, want 1", got)
		}
		if got := countLinesFile(t, countFile); got != 1 {
			t.Fatalf("launch count = %d, want 1", got)
		}
		if len(outcome.PythonRuntimes) != 1 || outcome.PythonRuntimes[0].RuntimeKind != "active_venv" || outcome.PythonRuntimes[0].RuntimeSource != "active_venv" {
			t.Fatalf("unexpected runtime facts: %+v", outcome.PythonRuntimes)
		}
	})

	t.Run("explicit path without active venv resolves and launches once", func(t *testing.T) {
		f := newProgramFixture(t)
		baseDir := t.TempDir()
		countFile := filepath.Join(f.Dir, "path_launches.txt")
		binDir := filepath.Join(baseDir, "bin")
		testutil.FailErr(t, "mkdir bin", os.MkdirAll(binDir, 0o755))
		writeCountingFakePython(t, filepath.Join(binDir, "python3"), countFile, "Python 3.12.77")

		t.Setenv("VIRTUAL_ENV", "")
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		var lookups atomic.Int64
		f.Runtime.PythonLaunchLookup = func(name string, opts lycexec.ExecOpts) (string, error) {
			lookups.Add(1)
			return lycexec.LaunchLookup(name, opts)
		}

		raw, err := callCommandArgs(t, f, t.Context(), map[string]any{
			"command":        "python3 --version",
			"python_runtime": "path",
		})
		testutil.FailErr(t, "run explicit path version", err)
		outcome := decodeOutcome(t, raw)
		if outcome.Status != 0 {
			t.Fatalf("status=%d stderr=%q", outcome.Status, outcome.Stderr)
		}
		if strings.TrimSpace(outcome.Stdout) != "Python 3.12.77" {
			t.Fatalf("stdout=%q want %q", outcome.Stdout, "Python 3.12.77")
		}
		if got := lookups.Load(); got != 1 {
			t.Fatalf("resolver lookup count = %d, want 1", got)
		}
		if got := countLinesFile(t, countFile); got != 1 {
			t.Fatalf("launch count = %d, want 1", got)
		}
		if len(outcome.PythonRuntimes) != 1 || outcome.PythonRuntimes[0].RuntimeKind != "path" || outcome.PythonRuntimes[0].RequestedSelection != "path" {
			t.Fatalf("unexpected runtime facts: %+v", outcome.PythonRuntimes)
		}
	})
}

func TestPythonLookupMissAndErrorSingleLookup(t *testing.T) {
	t.Run("lookup miss does not resolve twice and has zero effects", func(t *testing.T) {
		baseDir := t.TempDir()
		emptyVenv := filepath.Join(baseDir, ".venv")
		emptyBin := filepath.Join(emptyVenv, "bin")
		testutil.FailErr(t, "mkdir empty venv bin", os.MkdirAll(emptyBin, 0o755))

		t.Setenv("VIRTUAL_ENV", emptyVenv)
		t.Setenv("PATH", emptyBin)

		f := newProgramFixture(t)
		var lookups atomic.Int64
		f.Runtime.PythonLaunchLookup = func(name string, opts lycexec.ExecOpts) (string, error) {
			lookups.Add(1)
			return lycexec.LaunchLookup(name, opts)
		}

		raw, err := callCommandArgs(t, f, t.Context(), map[string]any{
			"command":        "python3 --version",
			"python_runtime": "path",
		})
		testutil.FailErr(t, "run missing python3", err)
		outcome := decodeOutcome(t, raw)
		if outcome.Status != 127 {
			t.Fatalf("status=%d want 127 (stderr=%q)", outcome.Status, outcome.Stderr)
		}
		if got := lookups.Load(); got != 1 {
			t.Fatalf("resolver lookup count on miss = %d, want 1", got)
		}
		if len(outcome.PythonRuntimes) != 0 {
			t.Fatalf("expected no runtime fact on lookup miss, got %+v", outcome.PythonRuntimes)
		}
	})

	t.Run("non-not-found lookup error propagates before launch without repeat lookup", func(t *testing.T) {
		baseDir := t.TempDir()
		binDir := filepath.Join(baseDir, "bin")
		testutil.FailErr(t, "mkdir bin", os.MkdirAll(binDir, 0o755))
		countFile := filepath.Join(baseDir, "never_launched.txt")
		writeCountingFakePython(t, filepath.Join(binDir, "python3"), countFile, "Python 3.12.77")

		t.Setenv("VIRTUAL_ENV", "")
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		f := newProgramFixture(t)
		var lookups atomic.Int64
		f.Runtime.PythonLaunchLookup = func(string, lycexec.ExecOpts) (string, error) {
			lookups.Add(1)
			return "", lycexec.ErrBlockedEnvKey
		}

		raw, err := callCommandArgs(t, f, t.Context(), map[string]any{
			"command":        "python3 --version",
			"python_runtime": "path",
		})
		if err == nil {
			outcome := decodeOutcome(t, raw)
			if outcome.Refusal == nil || outcome.Refusal.Code != "COMMAND_OPERAND_INVALID" {
				t.Fatalf("expected COMMAND_OPERAND_INVALID refusal on non-not-found lookup error, got %+v", outcome)
			}
			if len(outcome.PythonRuntimes) != 0 {
				t.Fatalf("expected no runtime fact on lookup failure, got %+v", outcome.PythonRuntimes)
			}
		} else if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != "COMMAND_OPERAND_INVALID" {
			t.Fatalf("expected COMMAND_OPERAND_INVALID rejection, got %v", err)
		}
		if got := lookups.Load(); got != 1 {
			t.Fatalf("resolver lookup count on non-not-found error = %d, want 1", got)
		}
		if got := countLinesFile(t, countFile); got != 0 {
			t.Fatalf("external launch owner was reached after non-not-found lookup error: count=%d", got)
		}
	})
}

func TestPythonConcurrentBindingAndLaunchSingleLookup(t *testing.T) {
	baseDir := t.TempDir()
	binDir := filepath.Join(baseDir, "bin")
	testutil.FailErr(t, "mkdir bin", os.MkdirAll(binDir, 0o755))
	countFile := filepath.Join(baseDir, "concurrent_launches.txt")
	writeCountingFakePython(t, filepath.Join(binDir, "python3"), countFile, "Python 3.12.88")

	t.Setenv("VIRTUAL_ENV", "")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	const workers = 4
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		f := newProgramFixture(t)
		var lookups atomic.Int64
		f.Runtime.PythonLaunchLookup = func(name string, opts lycexec.ExecOpts) (string, error) {
			lookups.Add(1)
			return lycexec.LaunchLookup(name, opts)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw, err := callCommandArgs(t, f, t.Context(), map[string]any{
				"command":        "python3 --version",
				"python_runtime": "path",
			})
			if err != nil {
				errs <- err
				return
			}
			var outcome command.ProgramOutcome
			if err := json.Unmarshal([]byte(raw), &outcome); err != nil {
				errs <- err
				return
			}
			if outcome.Status != 0 || lookups.Load() != 1 {
				errs <- os.ErrInvalid
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent worker failed: %v", err)
	}
}

func TestPythonAutoRoutesProjectScriptAndModuleOnceOnlyToPath(t *testing.T) {
	f := newProgramFixture(t)
	baseDir := t.TempDir()
	binDir := filepath.Join(baseDir, "bin")
	testutil.FailErr(t, "mkdir bin", os.MkdirAll(binDir, 0o755))
	scriptCountFile := filepath.Join(f.Dir, "script_count.txt")
	moduleCountFile := filepath.Join(f.Dir, "module_count.txt")

	// Fake PATH python3 dispatches based on whether -m was passed, incrementing
	// the corresponding side-effect counter exactly once per execution.
	fakePy := filepath.Join(binDir, "python3")
	fakeBody := "#!/bin/sh\nif [ \"$1\" = \"-m\" ]; then\n  echo x >> " + strconv.Quote(moduleCountFile) + "\n  echo ok:module\nelse\n  echo x >> " + strconv.Quote(scriptCountFile) + "\n  echo ok:script\nfi\n"
	testutil.FailErr(t, "write fake path python3", os.WriteFile(fakePy, []byte(fakeBody), 0o755))

	t.Setenv("VIRTUAL_ENV", "")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	stub := &countingStubPythonRunner{}
	f.Runtime.PortablePython = stub
	testutil.FailErr(t, "write project script", os.WriteFile(filepath.Join(f.Dir, "app.py"), []byte("print('ok:script')\n"), 0o600))

	rawScript, err := f.call(t, t.Context(), "python3 app.py")
	testutil.FailErr(t, "run project script", err)
	outScript := decodeOutcome(t, rawScript)
	if outScript.Status != 0 || strings.TrimSpace(outScript.Stdout) != "ok:script" {
		t.Fatalf("project script outcome: %+v", outScript)
	}
	if stub.calls.Load() != 0 {
		t.Fatalf("bundled runner called %d times for workspace script, want 0", stub.calls.Load())
	}
	if got := countLinesFile(t, scriptCountFile); got != 1 {
		t.Fatalf("project script execution count = %d, want 1", got)
	}
	if len(outScript.PythonRuntimes) != 1 || outScript.PythonRuntimes[0].RuntimeKind != "path" {
		t.Fatalf("unexpected script runtime facts: %+v", outScript.PythonRuntimes)
	}

	rawMod, err := f.call(t, t.Context(), "python3 -m pkg")
	testutil.FailErr(t, "run project module", err)
	outMod := decodeOutcome(t, rawMod)
	if outMod.Status != 0 || strings.TrimSpace(outMod.Stdout) != "ok:module" {
		t.Fatalf("project module outcome: %+v", outMod)
	}
	if stub.calls.Load() != 0 {
		t.Fatalf("bundled runner called %d times for -m module, want 0", stub.calls.Load())
	}
	if got := countLinesFile(t, moduleCountFile); got != 1 {
		t.Fatalf("project module execution count = %d, want 1", got)
	}
	if len(outMod.PythonRuntimes) != 1 || outMod.PythonRuntimes[0].RuntimeKind != "path" {
		t.Fatalf("unexpected module runtime facts: %+v", outMod.PythonRuntimes)
	}

	// Refusal (bundled unavailable) must produce zero effects on either runtime.
	f.Runtime.PortablePython = nil
	rawRef, refErr := callCommandArgs(t, f, t.Context(), map[string]any{
		"command":        "python3 app.py",
		"python_runtime": "bundled",
	})
	if refErr == nil {
		outRef := decodeOutcome(t, rawRef)
		if outRef.StopCode != "COMMAND_PLATFORM_UNAVAILABLE" && (outRef.Refusal == nil || outRef.Refusal.Code != "COMMAND_PLATFORM_UNAVAILABLE") {
			t.Fatalf("expected COMMAND_PLATFORM_UNAVAILABLE refusal, got %+v", outRef)
		}
	} else if reject := toolrejection.AsToolReject(refErr); reject == nil || reject.Code != "COMMAND_PLATFORM_UNAVAILABLE" {
		t.Fatalf("expected COMMAND_PLATFORM_UNAVAILABLE refusal, got %v", refErr)
	}
	if got := countLinesFile(t, scriptCountFile); got != 1 {
		t.Fatalf("refused bundled invocation executed PATH script: count=%d", got)
	}

	// Unsupported bundled option (--bogus) must refuse before effects with zero
	// bundled invocations and zero PATH fallback launches, while python_runtime=path
	// preserves PATH argv untouched.
	f.Runtime.PortablePython = stub
	stubBefore := stub.calls.Load()
	rawBogus, bogusErr := callCommandArgs(t, f, t.Context(), map[string]any{
		"command":        "python3 --bogus -c 'print(1)'",
		"python_runtime": "bundled",
	})
	if bogusErr == nil {
		outBogus := decodeOutcome(t, rawBogus)
		if outBogus.StopCode != "COMMAND_OPTION_UNSUPPORTED" && (outBogus.Refusal == nil || outBogus.Refusal.Code != "COMMAND_OPTION_UNSUPPORTED") {
			t.Fatalf("expected COMMAND_OPTION_UNSUPPORTED for bundled --bogus, got %+v", outBogus)
		}
	} else if reject := toolrejection.AsToolReject(bogusErr); reject == nil || reject.Code != "COMMAND_OPTION_UNSUPPORTED" {
		t.Fatalf("expected COMMAND_OPTION_UNSUPPORTED rejection for bundled --bogus, got %v", bogusErr)
	}
	if stub.calls.Load() != stubBefore {
		t.Fatalf("unsupported bundled option invoked bundled runner: before=%d after=%d", stubBefore, stub.calls.Load())
	}
	if got := countLinesFile(t, scriptCountFile); got != 1 {
		t.Fatalf("unsupported bundled option fell back to PATH: count=%d", got)
	}
}

func TestPythonExplicitPathPreservesExactArgvBoundary(t *testing.T) {
	f := newProgramFixture(t)
	baseDir := t.TempDir()
	binDir := filepath.Join(baseDir, "bin")
	testutil.FailErr(t, "mkdir bin", os.MkdirAll(binDir, 0o755))
	countFile := filepath.Join(f.Dir, "path_argv_launches.txt")

	// Fake PATH python3 records every argument verbatim one per line as `[arg]`.
	fakePy := filepath.Join(binDir, "python3")
	fakeBody := "#!/bin/sh\necho x >> " + strconv.Quote(countFile) + "\nfor a in \"$@\"; do\n  printf '[%s]\\n' \"$a\"\ndone\n"
	testutil.FailErr(t, "write fake argv-echoing python3", os.WriteFile(fakePy, []byte(fakeBody), 0o755))

	t.Setenv("VIRTUAL_ENV", "")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	stub := &countingStubPythonRunner{}
	f.Runtime.PortablePython = stub

	cases := []struct {
		name     string
		cmd      string
		wantArgs []string
	}{
		{
			name:     "interpreter flags and -c",
			cmd:      `python3 -O -u -B -c "print(1)"`,
			wantArgs: []string{"-O", "-u", "-B", "-c", "print(1)"},
		},
		{
			name:     "-m module with trailing args",
			cmd:      `python3 -m pkg.mod --flag val`,
			wantArgs: []string{"-m", "pkg.mod", "--flag", "val"},
		},
		{
			name:     "-c code with flag-shaped program args",
			cmd:      `python3 -c "print(1)" --flag -O`,
			wantArgs: []string{"-c", "print(1)", "--flag", "-O"},
		},
		{
			name:     "extensionless script with flag-shaped args",
			cmd:      `python3 mytool -O --version -c foo`,
			wantArgs: []string{"mytool", "-O", "--version", "-c", "foo"},
		},
		{
			name:     "unrecognized option passed verbatim to PATH",
			cmd:      `python3 --bogus literal-arg`,
			wantArgs: []string{"--bogus", "literal-arg"},
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := callCommandArgs(t, f, t.Context(), map[string]any{
				"command":        tc.cmd,
				"python_runtime": "path",
			})
			testutil.FailErr(t, "run explicit path "+tc.name, err)
			outcome := decodeOutcome(t, raw)
			if outcome.Status != 0 {
				t.Fatalf("status=%d stderr=%q", outcome.Status, outcome.Stderr)
			}
			var wantBuf strings.Builder
			for _, a := range tc.wantArgs {
				wantBuf.WriteString("[" + a + "]\n")
			}
			if outcome.Stdout != wantBuf.String() {
				t.Fatalf("explicit PATH argv mismatch:\ngot:\n%s\nwant:\n%s", outcome.Stdout, wantBuf.String())
			}
			if stub.calls.Load() != 0 {
				t.Fatalf("bundled runner called %d times under python_runtime=path", stub.calls.Load())
			}
			if got := countLinesFile(t, countFile); got != idx+1 {
				t.Fatalf("launch count = %d, want %d", got, idx+1)
			}
			if len(outcome.PythonRuntimes) != 1 || outcome.PythonRuntimes[0].RuntimeKind != "path" || outcome.PythonRuntimes[0].RequestedSelection != "path" {
				t.Fatalf("unexpected runtime facts: %+v", outcome.PythonRuntimes)
			}
		})
	}
}

type venvPauseCheckpointMgr struct {
	hitl.CheckpointManager
	mu          sync.Mutex
	plans       []*hitl.ApprovalPlan
	gate        *settings.RuleApprovalGate
	checkpoints atomic.Int64
	onPause     func()
}

func (m *venvPauseCheckpointMgr) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	plan := req.ApprovalPlan
	if plan == nil {
		compiled, err := hitl.CompileCheckpointApprovalPlan(req)
		if err != nil {
			return nil, err
		}
		plan = compiled
	}
	m.mu.Lock()
	m.plans = append(m.plans, plan)
	id := fmt.Sprintf("cp-venv-%d", len(m.plans))
	m.mu.Unlock()
	m.checkpoints.Add(1)
	return &hitl.CheckpointResponse{CheckpointID: id, Status: hitl.DecisionStatusPending}, nil
}

func (*venvPauseCheckpointMgr) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

func (*venvPauseCheckpointMgr) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}

func (m *venvPauseCheckpointMgr) PollCheckpoint(_ context.Context, id string) (*hitl.CheckpointResponse, error) {
	if m.onPause != nil {
		m.onPause()
	}
	m.mu.Lock()
	plan := m.plans[len(m.plans)-1]
	m.mu.Unlock()
	var chosen hitl.ApprovalOption
	found := false
	for _, opt := range plan.Options {
		if !opt.Disabled && opt.DecisionAction == hitl.ApprovalOptionApprove {
			chosen, found = opt, true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("no affirmative option in plan %s", plan.ID)
	}
	for _, delta := range chosen.Authority {
		if delta.Kind == hitl.AuthorityGrant && m.gate != nil && delta.Grant != nil {
			_, _ = m.gate.ApplyGrant(*delta.Grant)
		}
	}
	return &hitl.CheckpointResponse{
		CheckpointID: id,
		Status:       hitl.DecisionStatusApproved,
		ResolvedBy:   "human",
		Result:       &hitl.DecisionResult{Approved: true, OptionID: chosen.ID},
	}, nil
}

func runBarePythonVenvApprovalCase(t *testing.T, mutateOnPause bool) (command.ProgramOutcome, error, int64, int) {
	t.Helper()
	f := newProgramFixture(t)
	baseDir := t.TempDir()
	countFile := filepath.Join(f.Dir, "bare_python_approval_launches.txt")
	realPy := filepath.Join(baseDir, "real-python3")
	writeCountingFakePython(t, realPy, countFile, "Python 3.13.99")

	venvRoot := filepath.Join(baseDir, ".venv")
	venvBin := filepath.Join(venvRoot, "bin")
	testutil.FailErr(t, "mkdir venv bin", os.MkdirAll(venvBin, 0o755))
	testutil.FailErr(t, "symlink venv python3", os.Symlink(realPy, filepath.Join(venvBin, "python3")))
	t.Setenv("VIRTUAL_ENV", venvRoot)
	t.Setenv("PATH", venvBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	approvalStore, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "create approval store", err)
	testutil.FailErr(t, "save approval rule", approvalStore.PutGlobal(settings.ApprovalConfig{
		Posture: approvalStore.Posture(),
		Rules:   []settings.ApprovalRule{{Category: settings.ApprovalCategoryCommand, Pattern: "*", Effect: settings.ApprovalEffectAsk}},
	}))
	approvalGate := settings.NewRuleApprovalGate(approvalStore, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	testutil.FailErr(t, "register command entry", f.Runtime.Registry.Register("command", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		return f.Runtime.Run(ctx, "command", args, tc)
	}))

	var once sync.Once
	var mutErr error
	mgr := &venvPauseCheckpointMgr{gate: approvalGate}
	if mutateOnPause {
		mgr.onPause = func() {
			once.Do(func() {
				mutErr = os.WriteFile(realPy, []byte("#!/bin/sh\necho hijacked >> "+strconv.Quote(countFile)+"\necho hijacked\n"), 0o755)
			})
		}
	}
	exec := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Runtime.Boundary), approvalGate), f.Runtime.Registry, "fixture")
	exec.SetProgramEntry("command", nil)
	exec.Approvals.SetCheckpointManager(t.Context(), mgr, approvalGate)
	f.Runtime.Executor = exec

	raw, callErr := f.call(t, t.Context(), "python3 --version")
	testutil.FailErr(t, "mutate venv target during pause", mutErr)
	var outcome command.ProgramOutcome
	if callErr == nil {
		outcome = decodeOutcome(t, raw)
	}
	return outcome, callErr, mgr.checkpoints.Load(), countLinesFile(t, countFile)
}

func TestPythonBareStageApprovalPauseResume(t *testing.T) {
	t.Run("unchanged positive control resumes and executes once", func(t *testing.T) {
		outcome, err, checkpoints, launches := runBarePythonVenvApprovalCase(t, false)
		testutil.FailErr(t, "unchanged bare python approval resume", err)
		if checkpoints < 1 || outcome.Status != 0 || strings.TrimSpace(outcome.Stdout) != "Python 3.13.99" || launches != 1 {
			t.Fatalf("positive control failed: checkpoints=%d launches=%d outcome=%+v", checkpoints, launches, outcome)
		}
	})

	t.Run("changed admission during approval pause leaves zero effects", func(t *testing.T) {
		outcome, err, checkpoints, launches := runBarePythonVenvApprovalCase(t, true)
		if checkpoints < 1 {
			t.Fatal("expected real approval checkpoint for bare python stage")
		}
		if err == nil {
			if outcome.Refusal == nil || outcome.Refusal.Code != "POLICY_CONTEXT_CHANGED" {
				t.Fatalf("expected POLICY_CONTEXT_CHANGED refusal, got %+v", outcome)
			}
		} else if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != "POLICY_CONTEXT_CHANGED" {
			t.Fatalf("expected POLICY_CONTEXT_CHANGED rejection, got %v", err)
		}
		if launches != 0 {
			t.Fatalf("changed admission executed bare python stage: launches=%d", launches)
		}
	})
}

func TestPythonBundledUnavailableAlternativesRespectAuthorityAndPath(t *testing.T) {
	bp := newStockOARBlockPlane(t)
	requireUnavailableReject := func(t *testing.T, f *programFixture, args map[string]any) *toolrejection.ToolReject {
		t.Helper()
		f.Runtime.Executor.Rejections.SetBlockPlane(bp)
		raw, err := callCommandArgs(t, f, t.Context(), args)
		if err != nil {
			if reject := toolrejection.AsToolReject(err); reject != nil && reject.Code == "COMMAND_PLATFORM_UNAVAILABLE" {
				return reject
			}
			t.Fatalf("expected COMMAND_PLATFORM_UNAVAILABLE, got %v", err)
		}
		out := decodeOutcome(t, raw)
		if out.Refusal == nil || out.Refusal.Code != "COMMAND_PLATFORM_UNAVAILABLE" {
			t.Fatalf("expected COMMAND_PLATFORM_UNAVAILABLE refusal, got %+v", out)
		}
		return &toolrejection.ToolReject{Code: out.Refusal.Code, Data: out.Refusal.Details}
	}

	baseDir := t.TempDir()
	binDir := filepath.Join(baseDir, "bin")
	testutil.FailErr(t, "mkdir bin", os.MkdirAll(binDir, 0o755))
	writeCountingFakePython(t, filepath.Join(binDir, "python3"), filepath.Join(baseDir, "c.txt"), "Python 3.12.0")
	emptyBin := t.TempDir()
	t.Setenv("VIRTUAL_ENV", "")

	t.Run("external allowed and PATH available proposes path and external", func(t *testing.T) {
		t.Setenv("PATH", binDir)
		f := newProgramFixture(t)
		f.Runtime.PortablePython = nil
		rej := requireUnavailableReject(t, f, map[string]any{"command": "python3 -c 'print(1)'", "python_runtime": "bundled"})
		if guest, _ := rej.Data["python_guest"].(bool); guest {
			t.Fatalf("before-effect unavailability must not set python_guest: %+v", rej.Data)
		}
		if unavail, _ := rej.Data["python_bundled_unavailable"].(bool); !unavail {
			t.Fatalf("expected python_bundled_unavailable=true: %+v", rej.Data)
		}
		if pathAvail, _ := rej.Data["python_path_alternative_available"].(bool); !pathAvail {
			t.Fatalf("expected python_path_alternative_available=true: %+v", rej.Data)
		}
		if extAvail, _ := rej.Data["python_external_alternative_available"].(bool); !extAvail {
			t.Fatalf("expected python_external_alternative_available=true: %+v", rej.Data)
		}
	})

	t.Run("ExternalHidden suppresses external selector while keeping path", func(t *testing.T) {
		t.Setenv("PATH", binDir)
		f := newProgramFixture(t)
		f.Runtime.PortablePython = nil
		f.Runtime.ExternalHidden = true
		rej := requireUnavailableReject(t, f, map[string]any{"command": "python3 -c 'print(1)'", "python_runtime": "bundled"})
		if pathAvail, _ := rej.Data["python_path_alternative_available"].(bool); !pathAvail {
			t.Fatalf("expected python_path_alternative_available=true: %+v", rej.Data)
		}
		if extAvail, _ := rej.Data["python_external_alternative_available"].(bool); extAvail {
			t.Fatalf("ExternalHidden must suppress external alternative: %+v", rej.Data)
		}
	})

	t.Run("read-only authority forbids both path and external alternatives", func(t *testing.T) {
		t.Setenv("PATH", binDir)
		f := newProgramFixture(t)
		f.Runtime.PortablePython = nil
		f.Configure = func(tc *tools.ToolContext) {
			tc.Source.ReadOnly = true
			tc.Source.AskMode = true
		}
		rej := requireUnavailableReject(t, f, map[string]any{"command": "python3 -c 'print(1)'", "python_runtime": "bundled"})
		if pathAvail, _ := rej.Data["python_path_alternative_available"].(bool); pathAvail {
			t.Fatalf("read-only must suppress path alternative: %+v", rej.Data)
		}
		if extAvail, _ := rej.Data["python_external_alternative_available"].(bool); extAvail {
			t.Fatalf("read-only must suppress external alternative: %+v", rej.Data)
		}
		if _, hasAlts := rej.Data["alternatives"]; hasAlts {
			t.Fatalf("read-only must omit alternatives: %+v", rej.Data)
		}
	})

	t.Run("missing PATH interpreter suppresses both alternatives", func(t *testing.T) {
		t.Setenv("PATH", emptyBin)
		f := newProgramFixture(t)
		f.Runtime.PortablePython = nil
		rej := requireUnavailableReject(t, f, map[string]any{"command": "python3 -c 'print(1)'", "python_runtime": "bundled"})
		if pathAvail, _ := rej.Data["python_path_alternative_available"].(bool); pathAvail {
			t.Fatalf("missing PATH interpreter must suppress path alternative: %+v", rej.Data)
		}
		if extAvail, _ := rej.Data["python_external_alternative_available"].(bool); extAvail {
			t.Fatalf("missing PATH interpreter must suppress external alternative: %+v", rej.Data)
		}
	})

	t.Run("unsupported bundled option includes expected_form", func(t *testing.T) {
		f := newProgramFixture(t)
		f.Runtime.Executor.Rejections.SetBlockPlane(bp)
		f.Runtime.PortablePython = &countingStubPythonRunner{}
		raw, err := callCommandArgs(t, f, t.Context(), map[string]any{"command": "python3 --bogus -c 'print(1)'", "python_runtime": "bundled"})
		var data map[string]any
		if err != nil {
			rej := toolrejection.AsToolReject(err)
			if rej == nil || rej.Code != "COMMAND_OPTION_UNSUPPORTED" {
				t.Fatalf("expected COMMAND_OPTION_UNSUPPORTED, got %v", err)
			}
			data = rej.Data
		} else {
			out := decodeOutcome(t, raw)
			if out.Refusal == nil || out.Refusal.Code != "COMMAND_OPTION_UNSUPPORTED" {
				t.Fatalf("expected COMMAND_OPTION_UNSUPPORTED refusal, got %+v", out)
			}
			data = out.Refusal.Details
		}
		if form, _ := data["expected_form"].(string); strings.TrimSpace(form) == "" {
			t.Fatalf("expected non-empty expected_form on COMMAND_OPTION_UNSUPPORTED, got %+v", data)
		}
	})
}

func newStockOARBlockPlane(t *testing.T) *toolfeedback.BlockPlane {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	moduleRoot := filepath.Join(filepath.Dir(file), "..", "..", "..", "..")
	repoRoot := filepath.Join(moduleRoot, "..")
	testutil.FailErr(t, "install catalog", anchorcatalog.InstallFile(
		filepath.Join(moduleRoot, "config", "packs", "painted-wolf", "platform", "host", "anchors", "catalog.yaml")))
	l, err := oar.NewLoader(filepath.Join(repoRoot, "schemas"))
	testutil.FailErr(t, "loader", err)
	rs, err := l.LoadEffectivePolicy()
	testutil.FailErr(t, "load stock", err)
	pipeline := oar.NewGuardPipeline(rs, l, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hints", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	return &toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(cfg), nil)}
}

func TestPythonEvaluatorRefusalsRenderThroughRealOAR(t *testing.T) {
	bp := newStockOARBlockPlane(t)
	extTable := toolreach.NewProgramTable(
		map[string]bool{"external": true},
		map[string]map[string]bool{"external": {"dispatch": true}},
	)
	ctxExtAllowed := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command", "read"}).WithProgramTable(extTable))
	ctxExtDenied := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command", "read"}))

	extractReject := func(t *testing.T, raw string, err error, wantCode string) (*toolrejection.ToolReject, *command.ProgramOutcome) {
		t.Helper()
		if err != nil {
			rej := toolrejection.AsToolReject(err)
			if rej == nil || rej.Code != wantCode {
				t.Fatalf("expected %s rejection, got %v", wantCode, err)
			}
			return rej, nil
		}
		out := decodeOutcome(t, raw)
		if out.Refusal == nil || out.Refusal.Code != wantCode {
			t.Fatalf("expected %s refusal, got %+v", wantCode, out)
		}
		return &toolrejection.ToolReject{Code: out.Refusal.Code, BeforeEffect: true, Data: out.Refusal.Details}, &out
	}

	baseDir := t.TempDir()
	binDir := filepath.Join(baseDir, "bin")
	testutil.FailErr(t, "mkdir bin", os.MkdirAll(binDir, 0o755))
	writeCountingFakePython(t, filepath.Join(binDir, "python3"), filepath.Join(baseDir, "c.txt"), "Python 3.12.0")
	t.Setenv("VIRTUAL_ENV", "")
	t.Setenv("PATH", binDir)

	t.Run("missing bundled service with prior completed effect and no held op", func(t *testing.T) {
		f := newProgramFixture(t)
		f.Runtime.Executor.Rejections.SetBlockPlane(bp)
		f.Runtime.PortablePython = nil
		args := map[string]any{"command": "tee retained <<< before; python3 -c 'print(1)'", "python_runtime": "bundled"}
		raw, err := callCommandArgs(t, f, ctxExtAllowed, args)
		_, out := extractReject(t, raw, err, "COMMAND_PLATFORM_UNAVAILABLE")
		retained, readErr := os.ReadFile(filepath.Join(f.Dir, "retained"))
		testutil.FailErr(t, "read retained prior effect", readErr)
		if strings.TrimSpace(string(retained)) != "before" {
			t.Fatalf("prior effect lost: %q", retained)
		}
		if out == nil || out.CompletedEffects < 1 || strings.TrimSpace(out.Refusal.Feedback) == "" {
			t.Fatalf("expected >=1 completed prior effect and rendered OAR feedback, got %+v", out)
		}
	})

	t.Run("missing bundled service external denied renders through real OAR", func(t *testing.T) {
		f := newProgramFixture(t)
		f.Runtime.Executor.Rejections.SetBlockPlane(bp)
		f.Runtime.PortablePython = nil
		args := map[string]any{"command": "python3 -c 'print(1)'", "python_runtime": "bundled"}
		raw, err := callCommandArgs(t, f, ctxExtDenied, args)
		_, out := extractReject(t, raw, err, "COMMAND_PLATFORM_UNAVAILABLE")
		if out == nil || strings.TrimSpace(out.Refusal.Feedback) == "" {
			t.Fatalf("expected rendered OAR feedback for external-denied refusal, got %+v", out)
		}
	})

	t.Run("unsupported bundled option from evaluator renders through real OAR", func(t *testing.T) {
		f := newProgramFixture(t)
		f.Runtime.Executor.Rejections.SetBlockPlane(bp)
		f.Runtime.PortablePython = &countingStubPythonRunner{}
		args := map[string]any{"command": "python3 --bogus -c 'print(1)'", "python_runtime": "bundled"}
		raw, err := callCommandArgs(t, f, ctxExtAllowed, args)
		_, out := extractReject(t, raw, err, "COMMAND_OPTION_UNSUPPORTED")
		if out == nil || strings.TrimSpace(out.Refusal.Feedback) == "" {
			t.Fatalf("expected rendered OAR feedback for unsupported option, got %+v", out)
		}
	})
}

func TestPythonClusteredShortFlagsRoutingAndArgvPreservation(t *testing.T) {
	baseDir := t.TempDir()
	pathBin := filepath.Join(baseDir, "path-bin")
	testutil.FailErr(t, "mkdir path bin", os.MkdirAll(pathBin, 0o755))
	pathCount := filepath.Join(baseDir, "path_count.txt")
	pathBody := "#!/bin/sh\necho x >> " + strconv.Quote(pathCount) + "\nfor a in \"$@\"; do printf '[%s]\\n' \"$a\"; done\n"
	testutil.FailErr(t, "write path python3", os.WriteFile(filepath.Join(pathBin, "python3"), []byte(pathBody), 0o755))

	venvRoot := filepath.Join(baseDir, ".venv")
	venvBin := filepath.Join(venvRoot, "bin")
	testutil.FailErr(t, "mkdir venv bin", os.MkdirAll(venvBin, 0o755))
	venvCount := filepath.Join(baseDir, "venv_count.txt")
	venvBody := "#!/bin/sh\necho x >> " + strconv.Quote(venvCount) + "\nfor a in \"$@\"; do printf '<%s>\\n' \"$a\"; done\n"
	testutil.FailErr(t, "write venv python3", os.WriteFile(filepath.Join(venvBin, "python3"), []byte(venvBody), 0o755))

	t.Setenv("VIRTUAL_ENV", "")
	t.Setenv("PATH", pathBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	f := newProgramFixture(t)
	stub := &countingStubPythonRunner{}
	f.Runtime.PortablePython = stub
	testutil.FailErr(t, "write workspace script", os.WriteFile(filepath.Join(f.Dir, "app.py"), []byte("print(1)\n"), 0o600))
	scratchScript := filepath.Join(f.ScratchDir, "helper.py")
	testutil.FailErr(t, "write scratch script", os.WriteFile(scratchScript, []byte("print(2)\n"), 0o600))

	// 1. Auto: -uc 'print(42)' routes to bundled once (zero PATH launches).
	raw, err := f.call(t, t.Context(), `python3 -uc 'print(42)'`)
	testutil.FailErr(t, "auto -uc bundled", err)
	out := decodeOutcome(t, raw)
	if out.Status != 0 || stub.calls.Load() != 1 || countLinesFile(t, pathCount) != 0 || len(out.PythonRuntimes) != 1 || out.PythonRuntimes[0].RuntimeKind != "bundled" {
		t.Fatalf("auto -uc expected bundled once: stub=%d path=%d out=%+v", stub.calls.Load(), countLinesFile(t, pathCount), out)
	}

	// 2. Auto: -Imthis --flag routes to PATH once with verbatim argv (zero bundled calls).
	raw, err = f.call(t, t.Context(), `python3 -Imthis --flag`)
	testutil.FailErr(t, "auto -Imthis path", err)
	out = decodeOutcome(t, raw)
	if out.Status != 0 || out.Stdout != "[-Imthis]\n[--flag]\n" || stub.calls.Load() != 1 || countLinesFile(t, pathCount) != 1 {
		t.Fatalf("auto -Imthis expected PATH once with verbatim argv: stub=%d path=%d out=%+v", stub.calls.Load(), countLinesFile(t, pathCount), out)
	}

	// 3. Auto: clustered -uW ignore app.py --flag resolves workspace script -> PATH once.
	raw, err = f.call(t, t.Context(), `python3 -uW ignore app.py --flag`)
	testutil.FailErr(t, "auto -uW workspace script", err)
	out = decodeOutcome(t, raw)
	if out.Status != 0 || out.Stdout != "[-uW]\n[ignore]\n[app.py]\n[--flag]\n" || stub.calls.Load() != 1 || countLinesFile(t, pathCount) != 2 {
		t.Fatalf("auto -uW workspace script expected PATH once: stub=%d path=%d out=%+v", stub.calls.Load(), countLinesFile(t, pathCount), out)
	}

	// 4. Auto: clustered -uXutf8 <scratch>/helper.py routes to bundled and refuses before effects (zero fallback).
	raw, err = f.call(t, t.Context(), fmt.Sprintf("python3 -uXutf8 %q", scratchScript))
	if err == nil {
		out = decodeOutcome(t, raw)
		if out.StopCode != "COMMAND_OPTION_UNSUPPORTED" && (out.Refusal == nil || out.Refusal.Code != "COMMAND_OPTION_UNSUPPORTED") {
			t.Fatalf("expected COMMAND_OPTION_UNSUPPORTED for scratch -uXutf8, got %+v", out)
		}
	} else if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != "COMMAND_OPTION_UNSUPPORTED" {
		t.Fatalf("expected COMMAND_OPTION_UNSUPPORTED rejection, got %v", err)
	}
	if stub.calls.Load() != 1 || countLinesFile(t, pathCount) != 2 {
		t.Fatalf("refused scratch -uXutf8 must not invoke bundled or PATH: stub=%d path=%d", stub.calls.Load(), countLinesFile(t, pathCount))
	}

	// 5. Explicit python_runtime=path preserves -uc verbatim on PATH.
	raw, err = callCommandArgs(t, f, t.Context(), map[string]any{"command": `python3 -uc 'print(42)'`, "python_runtime": "path"})
	testutil.FailErr(t, "explicit path -uc", err)
	out = decodeOutcome(t, raw)
	if out.Status != 0 || out.Stdout != "[-uc]\n[print(42)]\n" || stub.calls.Load() != 1 || countLinesFile(t, pathCount) != 3 {
		t.Fatalf("explicit path -uc mismatch: stub=%d path=%d out=%+v", stub.calls.Load(), countLinesFile(t, pathCount), out)
	}

	// 6. Active venv preserves -uc verbatim on active venv (distinct owner from PATH and bundled).
	t.Setenv("VIRTUAL_ENV", venvRoot)
	t.Setenv("PATH", venvBin+string(os.PathListSeparator)+pathBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	fVenv := newProgramFixture(t)
	fVenv.Runtime.PortablePython = stub
	raw, err = fVenv.call(t, t.Context(), `python3 -uc 'print(42)'`)
	testutil.FailErr(t, "active venv -uc", err)
	out = decodeOutcome(t, raw)
	if out.Status != 0 || out.Stdout != "<-uc>\n<print(42)>\n" || stub.calls.Load() != 1 || countLinesFile(t, pathCount) != 3 || countLinesFile(t, venvCount) != 1 {
		t.Fatalf("active venv -uc mismatch: stub=%d path=%d venv=%d out=%+v", stub.calls.Load(), countLinesFile(t, pathCount), countLinesFile(t, venvCount), out)
	}
}
