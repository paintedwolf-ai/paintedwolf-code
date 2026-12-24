package command_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/httpevidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestReadOnlyNativeInvestigationSurvivesPolicyMutationBarriers(t *testing.T) {
	for _, code := range []string{"POLICY_CONTEXT_CHANGED", "POLICY_CONTEXT_UNAVAILABLE"} {
		t.Run(code, func(t *testing.T) {
			invoked, reads, mutations := 0, 0, 0
			f := policyOperandFixture(t, "write", &invoked)
			ctx := tools.WithAgentPolicy(t.Context(), func(_ context.Context, targets []agentpolicy.Target) error {
				for _, target := range targets {
					if target.Mutation {
						mutations++
						return &toolrejection.ToolReject{Code: policycodetest.Resolve(t, code)}
					}
					reads++
				}
				return nil
			})
			raw, err := f.Call(t, ctx, "pwd; tee nested/target")
			testutil.FailErr(t, "run read-only investigation before mutation barrier", err)
			var result struct {
				Stdout string `json:"stdout"`
				Status int    `json:"status"`
			}
			testutil.FailErr(t, "decode policy classification outcome", json.Unmarshal([]byte(raw), &result))
			if result.Stdout != f.Dir+"\n" || result.Status == 0 || invoked != 0 || reads == 0 || mutations != 1 {
				t.Fatalf("policy classification outcome=%s reads=%d mutations=%d mutation dispatches=%d", raw, reads, mutations, invoked)
			}
		})
	}
}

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

func (r *recordingPythonRunner) last() command.PythonExecutionRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requests[len(r.requests)-1]
}

func newPythonCommandFixture(t *testing.T, runner command.PythonRunner) *programtest.Fixture {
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

func TestManagedPytestPortAndHeaderRefusals(t *testing.T) {
	for _, stop := range []command.PythonExecutionResponse{
		{StopCode: policycode.SandboxTryLoopbackConnect, Port: 7413},
		{StopCode: policycode.HttpRequestHeaderControlled, ControlledHeader: "Upgrade"},
	} {
		t.Run(stop.StopCode.String(), func(t *testing.T) {
			runner := &recordingPythonRunner{fn: func(context.Context, command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
				return stop, nil
			}}
			fx := newPythonCommandFixture(t, runner)
			raw, err := fx.Call(t, t.Context(), "pytest -q")
			testutil.FailErr(t, "invoke managed pytest", err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "decode pytest refusal", json.Unmarshal([]byte(raw), &out))
			if runner.count() != 1 || out.Refusal == nil || out.Refusal.Code != stop.StopCode.String() {
				t.Fatal("pytest did not preserve the native stop")
			}
			port, hasPort := out.Refusal.Details["port"]
			if hasPort != (stop.Port != 0) || (hasPort && port != float64(stop.Port)) {
				t.Fatalf("refusal port = %v, present = %t", port, hasPort)
			}
			header, hasHeader := out.Refusal.Details["controlled_header"]
			if hasHeader != (stop.ControlledHeader != "") || (hasHeader && header != stop.ControlledHeader) {
				t.Fatalf("refusal header = %v, present = %t", header, hasHeader)
			}
		})
	}
}

// A managed run counts as the effect it had, whether it ended or was stopped.
func TestManagedPythonEffectsReachTheOutcome(t *testing.T) {
	for _, stop := range []policycode.Code{{}, policycode.HttpRequestFailed} {
		for _, tc := range []struct{ completed, uncertain, wantCompleted, wantUncertain int }{
			{},
			{completed: 3, wantCompleted: 1},
			{uncertain: 1, wantUncertain: 1},
			{completed: 3, uncertain: 1, wantUncertain: 1},
		} {
			t.Run(fmt.Sprintf("stopped=%t/completed=%d/uncertain=%d", !stop.IsZero(), tc.completed, tc.uncertain), func(t *testing.T) {
				fx := newPythonCommandFixture(t, &recordingPythonRunner{fn: func(context.Context, command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
					return command.PythonExecutionResponse{StopCode: stop, CompletedEffects: tc.completed, UncertainEffects: tc.uncertain}, nil
				}})
				raw, err := fx.Call(t, t.Context(), "pytest -q")
				testutil.FailErr(t, "run managed pytest", err)
				var out command.ProgramOutcome
				testutil.FailErr(t, "decode outcome", json.Unmarshal([]byte(raw), &out))
				if out.CompletedEffects != tc.wantCompleted || out.UncertainEffects != tc.wantUncertain {
					t.Fatalf("completed %d uncertain %d, want %d and %d", out.CompletedEffects, out.UncertainEffects, tc.wantCompleted, tc.wantUncertain)
				}
			})
		}
	}
}

func TestCommandPythonUsesAuthorizedEnvironment(t *testing.T) {
	interpreter, err := exec.LookPath("python3")
	testutil.FailErr(t, "locate test interpreter", err)
	for _, offered := range []bool{false, true} {
		runner := &recordingPythonRunner{}
		fx := newPythonCommandFixture(t, runner)
		fx.Configure = func(tc *tools.ToolContext) {
			tc.Turn.TurnOfferedToolNames = []string{"command"}
			if offered {
				tc.Turn.TurnOfferedToolNames = append(tc.Turn.TurnOfferedToolNames, "python")
			}
		}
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

func TestPortablePythonReadOnlyUsesFrozenCommandEffects(t *testing.T) {
	runner := &recordingPythonRunner{}
	fx := newPythonCommandFixture(t, runner)
	classes, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "compile read-only profile effects", err)
	fx.Runtime.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{ID: "fixture", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: classes}}
	})
	testutil.FailErr(t, "create command working directory", os.Mkdir(filepath.Join(fx.Dir, "nested"), 0o755))
	out, err := fx.Call(t, t.Context(), "cd nested && pytest -q")
	testutil.FailErr(t, "invoke Python through read-only command", err)
	if runner.count() != 1 {
		t.Fatalf("portable runner calls = %d, want 1 (out=%s)", runner.count(), out)
	}
	got := runner.last()
	wantCWD := filepath.ToSlash(filepath.Join(fx.Dir, "nested"))
	if !got.ReadOnly || got.CWD != wantCWD {
		t.Fatalf("portable runner authority = read-only %v, cwd %q, want read-only %q", got.ReadOnly, got.CWD, wantCWD)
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
			if req.Mode == pythonruntime.ModeCLI && req.CLI == "pytest" {
				return command.PythonExecutionResponse{
					ExitCode: 0,
					Stdout:   "portable-pytest:" + strings.Join(req.Args, " ") + "\n",
				}, nil
			}
			return command.PythonExecutionResponse{ExitCode: 1}, nil
		},
	}
	fx := newPythonCommandFixture(t, runner)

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

func TestManagedPytestHTTPStopFacts(t *testing.T) {
	hops := httpevidence.RedirectHops{{Status: 307, URL: "https://example.org/start", Location: "https://example.org/next"}}
	wantHops := []any{map[string]any{"status": float64(307), "url": "https://example.org/start", "location": "https://example.org/next"}}
	refs := []string{"{{paintedwolf-secret:00000000-0000-4000-8000-000000000001}}"}
	for _, tc := range []struct {
		name string
		stop command.PythonExecutionResponse
		want map[string]any
	}{
		{"protected redirect", command.PythonExecutionResponse{StopCode: policycode.HttpRequestFailed, Redirects: hops, RedirectSecretReferences: refs}, map[string]any{"redirects": wantHops, "redirect_secret_references": []any{refs[0]}}},
		{"outside slot", command.PythonExecutionResponse{StopCode: policycode.SecretReferenceOutsideSink, SecretRequestPosition: "json_key"}, map[string]any{"secret_request_position": "json_key"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &recordingPythonRunner{fn: func(context.Context, command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
				return tc.stop, nil
			}}
			fx := newPythonCommandFixture(t, runner)
			raw, err := fx.Call(t, t.Context(), "pytest -q")
			testutil.FailErr(t, "run managed pytest refusal", err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "decode managed pytest refusal", json.Unmarshal([]byte(raw), &out))
			if runner.count() != 1 || out.Refusal == nil || out.Refusal.Code != tc.stop.StopCode.String() || out.Refusal.Details["python_guest"] != true {
				t.Fatal("command refusal lost its code or Python provenance")
			}
			for _, key := range []string{"redirects", "redirect_secret_references", "secret_request_position"} {
				want, expected := tc.want[key]
				got, present := out.Refusal.Details[key]
				if present != expected || !reflect.DeepEqual(got, want) {
					t.Errorf("incorrect pytest refusal field %s", key)
				}
			}
		})
	}
}
