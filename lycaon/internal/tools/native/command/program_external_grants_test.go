package command_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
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

	t.Run("active venv identity revalidated across real approval pause and resume", func(t *testing.T) {
		f := newProgramFixture(t)
		baseDir := t.TempDir()
		countFile := filepath.Join(f.Dir, "venv_pause_launches.txt")
		realPy := filepath.Join(baseDir, "real-python3")
		writeCountingFakePython(t, realPy, countFile, "Python 3.13.99")

		venvRoot := filepath.Join(baseDir, ".venv")
		venvBin := filepath.Join(venvRoot, "bin")
		testutil.FailErr(t, "mkdir venv bin", os.MkdirAll(venvBin, 0o755))
		venvPy := filepath.Join(venvBin, "python3")
		testutil.FailErr(t, "symlink venv python3", os.Symlink(realPy, venvPy))

		t.Setenv("VIRTUAL_ENV", venvRoot)
		t.Setenv("PATH", venvBin+string(os.PathListSeparator)+os.Getenv("PATH"))

		approvalStore, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
		testutil.FailErr(t, "create approval store", err)
		testutil.FailErr(t, "save approval rule", approvalStore.PutGlobal(settings.ApprovalConfig{
			Posture: approvalStore.Posture(),
			Rules: []settings.ApprovalRule{{
				Category: settings.ApprovalCategoryCommand,
				Pattern:  "*",
				Effect:   settings.ApprovalEffectAsk,
			}},
		}))
		approvalGate := settings.NewRuleApprovalGate(approvalStore, settingstest.EmptySources()).(*settings.RuleApprovalGate)
		testutil.FailErr(t, "register command entry", f.Runtime.Registry.Register("command", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			return f.Runtime.Run(ctx, "command", args, tc)
		}))

		var once sync.Once
		var mutErr error
		mgr := &venvPauseCheckpointMgr{
			gate: approvalGate,
			onPause: func() {
				once.Do(func() {
					// Replace the executable behind the unchanged symlink while paused at approval.
					mutErr = os.WriteFile(realPy, []byte("#!/bin/sh\necho hijacked >> "+strconv.Quote(countFile)+"\necho hijacked\n"), 0o755)
				})
			},
		}
		exec := toolexecution.NewExecutor(
			toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Runtime.Boundary), approvalGate),
			f.Runtime.Registry,
			"fixture",
		)
		exec.SetProgramEntry("command", nil)
		exec.Approvals.SetCheckpointManager(t.Context(), mgr, approvalGate)
		f.Runtime.Executor = exec

		raw, err := f.call(t, t.Context(), "python3 --version")
		testutil.FailErr(t, "mutate venv target during pause", mutErr)
		if mgr.checkpoints.Load() < 1 {
			t.Fatal("expected real approval checkpoint to be reached for active venv stage")
		}
		if err == nil {
			outcome := decodeOutcome(t, raw)
			if outcome.Refusal == nil || outcome.Refusal.Code != "POLICY_CONTEXT_CHANGED" {
				t.Fatalf("expected POLICY_CONTEXT_CHANGED after venv target replaced during approval, got %+v", outcome)
			}
		} else if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != "POLICY_CONTEXT_CHANGED" {
			t.Fatalf("expected POLICY_CONTEXT_CHANGED rejection, got %v", err)
		}
		if got := countLinesFile(t, countFile); got != 0 {
			t.Fatalf("replaced venv interpreter launched after approval pause: count=%d", got)
		}
	})

	t.Run("concurrent binding and launch is race free with single lookup each", func(t *testing.T) {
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
	})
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
