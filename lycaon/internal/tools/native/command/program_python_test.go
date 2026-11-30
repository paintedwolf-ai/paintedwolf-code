package command_test

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

type recordingPythonRunner struct {
	mu       sync.Mutex
	requests []command.PythonExecutionRequest
	fn       func(context.Context, command.PythonExecutionRequest) (command.PythonExecutionResponse, error)
}

func (r *recordingPythonRunner) ExecuteCommand(ctx context.Context, req command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
	r.mu.Lock()
	r.requests = append(r.requests, req)
	r.mu.Unlock()
	if r.fn != nil {
		return r.fn(ctx, req)
	}
	return command.PythonExecutionResponse{ExitCode: 0, Stdout: "wasi\n"}, nil
}

func (r *recordingPythonRunner) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.requests)
}

func newPythonCommandFixture(t *testing.T, runner command.PythonRunner, directOffered bool) *programtest.Fixture {
	t.Helper()
	fx := programtest.New(t, programtest.Options{
		Publication: func(dir string) commandprogram.OutputPublication {
			return fileOutputPublication{dir: dir}
		},
	})
	classes, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec)
	testutil.FailErr(t, "compile profile effects", err)
	fx.Runtime.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{
			ID:             "fixture",
			Tools:          map[string]bool{"command": true, "python": true, "verify": true, "summarize": true, "survey_repo": true, "code_rewrite": true},
			CommandEffects: classes,
		}}
	})
	fx.Runtime.PortablePython = runner
	if directOffered {
		fx.Configure = func(tc *tools.ToolContext) { tc.Turn.TurnOfferedToolNames = []string{"python", "command"} }
	}
	return fx
}

type fileOutputPublication struct{ dir string }

func (p fileOutputPublication) Open(_ context.Context, dest commandprogram.OutputDestination) (commandprogram.StagedOutput, error) {
	return &fileStage{path: filepath.Join(p.dir, dest.Target.Value)}, nil
}

type fileStage struct {
	path string
	buf  []byte
}

func (s *fileStage) Write(p []byte) (int, error) {
	s.buf = append(s.buf, p...)
	return len(p), nil
}

func (s *fileStage) Publish(context.Context) (commandprogram.OutputPublished, error) {
	if err := os.WriteFile(s.path, s.buf, 0o600); err != nil {
		return commandprogram.OutputPublished{}, err
	}
	return commandprogram.OutputPublished{}, nil
}

func (s *fileStage) Abandon(context.Context) error { return nil }

func TestCommandPythonUsesAuthorizedEnvironment(t *testing.T) {
	interpreter, err := exec.LookPath("python3")
	testutil.FailErr(t, "locate test interpreter", err)
	for _, offered := range []bool{false, true} {
		runner := &recordingPythonRunner{}
		fx := newPythonCommandFixture(t, runner, offered)
		bin := filepath.Join(fx.Dir, ".venv", "bin")
		testutil.FailErr(t, "create environment", os.MkdirAll(bin, 0755))
		for _, alias := range []string{"python", "python3"} {
			testutil.FailErr(t, "install interpreter marker", os.WriteFile(filepath.Join(bin, alias), []byte("#!/bin/sh\necho selected-"+alias+" >&2\nexec '"+interpreter+"' \"$@\"\n"), 0755))
		}
		testutil.FailErr(t, "install local module", os.WriteFile(filepath.Join(fx.Dir, "fixture.py"), []byte("print('local-fixture')\n"), 0600))
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		for _, tc := range []struct {
			src, want, marker string
			status            int
		}{
			{`python -c 'print(31)'`, "31", "selected-python", 0},
			{"python3 <<'PYCODE'\nprint(42)\nPYCODE", "42", "selected-python3", 0},
			{"python3 -m fixture", "local-fixture", "selected-python3", 0},
			{"python fixture.py", "local-fixture", "selected-python", 0},
			{"external -- python3 fixture.py", "local-fixture", "selected-python3", 0},
			{"./.venv/bin/python fixture.py", "local-fixture", "selected-python", 0},
			{"python3 -m nonexistent_preview_module", "No module named", "selected-python3", 1},
		} {
			out, err := fx.Call(t, t.Context(), tc.src)
			testutil.FailErr(t, "run selected interpreter", err)
			var outcome command.ProgramOutcome
			testutil.FailErr(t, "decode Python result", json.Unmarshal([]byte(out), &outcome))
			if outcome.Refusal != nil || outcome.Status != tc.status || !strings.Contains(outcome.Stdout+outcome.Stderr, tc.want) || strings.Count(outcome.Stderr, tc.marker) != 1 || runner.count() != 0 {
				t.Fatalf("offered=%t command=%s: %s", offered, tc.src, out)
			}
		}
		// An Ask call cannot run an arbitrary installed process. A subsequent
		// Agent call on the same fixture gets ordinary external admission.
		fx.Configure = func(tc *tools.ToolContext) {
			tc.Source.AskMode = true
			tc.Source.ReadOnly = true
			tc.Turn.TurnOfferedToolNames = []string{"python", "command"}
		}
		out, err := fx.Call(t, t.Context(), "python3 fixture.py")
		testutil.FailErr(t, "run read-only control", err)
		var denied command.ProgramOutcome
		testutil.FailErr(t, "decode read-only control", json.Unmarshal([]byte(out), &denied))
		if denied.Refusal == nil || strings.Contains(denied.Stdout, "local-fixture") || denied.StopCode == "PYTHON_TOOL_REQUIRED" {
			t.Fatalf("read-only external execution: %s", out)
		}
		fx.Configure = func(tc *tools.ToolContext) { tc.Turn.TurnOfferedToolNames = []string{"command"} }
		out, err = fx.Call(t, t.Context(), "python3 fixture.py")
		testutil.FailErr(t, "run after mode switch", err)
		if !strings.Contains(out, "local-fixture") || runner.count() != 0 {
			t.Fatalf("unexpected environment after mode switch: %s", out)
		}
		out, err = fx.Call(t, t.Context(), "./missing/bin/python3 fixture.py")
		testutil.FailErr(t, "run missing interpreter", err)
		var missing command.ProgramOutcome
		testutil.FailErr(t, "decode missing interpreter", json.Unmarshal([]byte(out), &missing))
		if missing.Status != 127 || missing.Refusal != nil || missing.ExecutedChildren != 1 || runner.count() != 0 {
			t.Fatalf("missing interpreter: %s", out)
		}
	}
}

func TestExternalPythonAndProjectInterpreterBypassRoutingGuard(t *testing.T) {
	runner := &recordingPythonRunner{}
	fx := newPythonCommandFixture(t, runner, true)

	// 1. Explicit project interpreter script at ./.venv/bin/python
	venvBin := filepath.Join(fx.Dir, ".venv", "bin")
	if err := os.MkdirAll(venvBin, 0o750); err != nil {
		testutil.FailErr(t, "mkdir .venv/bin", err)
	}
	projPy := filepath.Join(venvBin, "python")
	if err := os.WriteFile(projPy, []byte("#!/bin/sh\necho project-venv-python\n"), 0o700); err != nil {
		testutil.FailErr(t, "write fake project python", err)
	}
	out, err := fx.Call(t, t.Context(), `./.venv/bin/python -c 'print(1)'`)
	if err != nil {
		testutil.FailErr(t, "Call ./.venv/bin/python", err)
	}
	if strings.Contains(out, pythoncatalog.RoutingCodePythonToolRequired) {
		t.Fatalf("explicit project interpreter must not trigger PYTHON_TOOL_REQUIRED:\n%s", out)
	}
	if !strings.Contains(out, "project-venv-python") {
		t.Fatalf("expected project interpreter stdout, got:\n%s", out)
	}
	if runner.count() != 0 {
		t.Fatalf("portable runner should not run for explicit project interpreter, got %d calls", runner.count())
	}

	// 2. Explicit `external -- python3` bypasses PYTHON_TOOL_REQUIRED and runs external process
	out, err = fx.Call(t, t.Context(), `external -- python3 -c 'import sys; print(sys.platform)'`)
	if err != nil {
		testutil.FailErr(t, "Call external -- python3", err)
	}
	if !strings.Contains(out, runtime.GOOS) {
		t.Fatalf("expected explicit host interpreter platform %q, got:\n%s", runtime.GOOS, out)
	}
	if runner.count() != 0 {
		t.Fatalf("portable runner should not run for external -- python3, got %d calls", runner.count())
	}
}

func TestManagedPytestAndMarkdownItDispatchAndProjectPytestPreserved(t *testing.T) {
	runner := &recordingPythonRunner{
		fn: func(_ context.Context, req command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
			if req.Mode == pythonruntime.ModeCLI && req.CLI == "markdown-it" {
				body, _ := io.ReadAll(req.Stdin)
				return command.PythonExecutionResponse{
					ExitCode: 0,
					Stdout:   "<h1>" + strings.TrimSpace(string(body)) + "</h1>\n",
				}, nil
			}
			if req.Mode == pythonruntime.ModeModule && req.Module == "pytest" {
				return command.PythonExecutionResponse{
					ExitCode: 0,
					Stdout:   "portable-pytest:" + strings.Join(req.Args, " ") + "\n",
				}, nil
			}
			return command.PythonExecutionResponse{ExitCode: 1}, nil
		},
	}
	fx := newPythonCommandFixture(t, runner, true)

	// 1. Managed markdown-it via pipe
	out, err := fx.Call(t, t.Context(), `printf 'hello\n' | markdown-it`)
	if err != nil {
		testutil.FailErr(t, "Call markdown-it", err)
	}
	if !strings.Contains(out, "<h1>hello</h1>") {
		t.Fatalf("expected managed markdown-it output, got:\n%s", out)
	}

	// 2. Managed pytest (must NOT return COMMAND_NATIVE_FORM_UNSUPPORTED)
	out, err = fx.Call(t, t.Context(), `pytest -q -k smoke`)
	if err != nil {
		testutil.FailErr(t, "Call pytest", err)
	}
	if strings.Contains(out, "COMMAND_NATIVE_FORM_UNSUPPORTED") {
		t.Fatalf("managed pytest returned COMMAND_NATIVE_FORM_UNSUPPORTED:\n%s", out)
	}
	if !strings.Contains(out, "portable-pytest:-q -k smoke") {
		t.Fatalf("expected managed pytest output, got:\n%s", out)
	}

	// 3. Project-installed ./.venv/bin/pytest runs as explicit external process
	venvBin := filepath.Join(fx.Dir, ".venv", "bin")
	if err := os.MkdirAll(venvBin, 0o750); err != nil {
		testutil.FailErr(t, "mkdir .venv/bin", err)
	}
	projPytest := filepath.Join(venvBin, "pytest")
	if err := os.WriteFile(projPytest, []byte("#!/bin/sh\necho project-venv-pytest\n"), 0o700); err != nil {
		testutil.FailErr(t, "write fake project pytest", err)
	}
	beforeCalls := runner.count()
	out, err = fx.Call(t, t.Context(), `./.venv/bin/pytest -q`)
	if err != nil {
		testutil.FailErr(t, "Call ./.venv/bin/pytest", err)
	}
	if !strings.Contains(out, "project-venv-pytest") {
		t.Fatalf("expected project pytest output, got:\n%s", out)
	}
	if runner.count() != beforeCalls {
		t.Fatalf("portable runner should not intercept ./.venv/bin/pytest")
	}
}
