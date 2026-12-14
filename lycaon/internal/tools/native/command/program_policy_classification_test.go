package command_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/httpevidence"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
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
						return &toolrejection.ToolReject{Code: code}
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
			Tools:          map[string]bool{"command": true, "verify": true, "summarize": true, "survey_repo": true, "code_rewrite": true},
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
	for _, stop := range []*toolrejection.ToolReject{
		{Code: "SANDBOX_TRY_LOOPBACK_CONNECT", Data: map[string]any{"port": uint16(7413)}},
		{Code: "HTTP_REQUEST_HEADER_CONTROLLED", Data: map[string]any{"controlled_header": "Upgrade"}},
	} {
		t.Run(stop.Code, func(t *testing.T) {
			runner := &recordingPythonRunner{fn: func(context.Context, command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
				return command.PythonExecutionResponse{StopReject: stop}, nil
			}}
			fx := newPythonCommandFixture(t, runner)
			raw, err := fx.Call(t, t.Context(), "pytest -q")
			testutil.FailErr(t, "invoke managed pytest", err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "decode pytest refusal", json.Unmarshal([]byte(raw), &out))
			if runner.count() != 1 || out.Refusal == nil || out.Refusal.Code != stop.Code {
				t.Fatal("pytest did not preserve the native stop")
			}
			port, hasPort := out.Refusal.Details["port"]
			wantPort, wantsPort := stop.Data["port"].(uint16)
			if hasPort != wantsPort || (hasPort && port != float64(wantPort)) {
				t.Fatalf("refusal port = %v, present = %t", port, hasPort)
			}
			header, hasHeader := out.Refusal.Details["controlled_header"]
			wantHeader, wantsHeader := stop.Data["controlled_header"]
			if hasHeader != wantsHeader || (hasHeader && header != wantHeader) {
				t.Fatalf("refusal header = %v, present = %t", header, hasHeader)
			}
		})
	}
}

func TestCommandPythonUsesAuthorizedEnvironment(t *testing.T) {
	interpreter, err := exec.LookPath("python3")
	testutil.FailErr(t, "locate test interpreter", err)
	for _, active := range []bool{false, true} {
		t.Run(fmt.Sprintf("active=%t", active), func(t *testing.T) {
			runner := &recordingPythonRunner{}
			fx := newPythonCommandFixture(t, runner)
			fx.Configure = func(tc *tools.ToolContext) {
				tc.Turn.TurnOfferedToolNames = []string{"command"}
			}
			root := filepath.Join(fx.Dir, ".venv")
			bin := filepath.Join(root, "bin")
			if active {
				t.Setenv("VIRTUAL_ENV", root)
			} else {
				t.Setenv("VIRTUAL_ENV", "")
			}
			testutil.FailErr(t, "create environment", os.MkdirAll(bin, 0755))
			for _, alias := range []string{"python", "python3"} {
				testutil.FailErr(t, "install interpreter marker", os.WriteFile(filepath.Join(bin, alias), []byte("#!/bin/sh\necho selected-"+alias+" >&2\nexec '"+interpreter+"' \"$@\"\n"), 0755))
			}
			testutil.FailErr(t, "install local module", os.WriteFile(filepath.Join(fx.Dir, "fixture.py"), []byte("print('local-fixture')\n"), 0600))
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			// Only an activated environment takes precedence over bundled inline code.
			bundled := 0
			for _, tc := range []struct {
				src, want, marker string
				status            int
				inline            bool
			}{
				{`python -c 'print(31)'`, "31", "selected-python", 0, true},
				{"python3 <<'PYCODE'\nprint(42)\nPYCODE", "42", "selected-python3", 0, true},
				{"python3 -m fixture", "local-fixture", "selected-python3", 0, false},
				{"python fixture.py", "local-fixture", "selected-python", 0, false},
				{"external -- python3 fixture.py", "local-fixture", "selected-python3", 0, false},
				{"./.venv/bin/python fixture.py", "local-fixture", "selected-python", 0, false},
				{"python3 -m nonexistent_preview_module", "No module named", "selected-python3", 1, false},
			} {
				out, err := fx.Call(t, t.Context(), tc.src)
				testutil.FailErr(t, "run selected interpreter", err)
				outcome := decodeOutcome(t, out)
				if tc.inline && !active {
					bundled++
					if outcome.Refusal != nil || outcome.Status != 0 || outcome.Stdout != "wasi\n" || outcome.Stderr != "" || runner.count() != bundled {
						t.Fatalf("dormant environment intercepted %q: %s", tc.src, out)
					}
					continue
				}
				if tc.inline && (len(outcome.PythonRuntimes) != 1 || outcome.PythonRuntimes[0].RuntimeKind != "active_venv" || outcome.PythonRuntimes[0].ActiveVenv != root) {
					t.Fatalf("missing active environment identity: %s", out)
				}
				if outcome.Refusal != nil || outcome.Status != tc.status || !strings.Contains(outcome.Stdout+outcome.Stderr, tc.want) || strings.Count(outcome.Stderr, tc.marker) != 1 || runner.count() != bundled {
					t.Fatalf("command=%s: %s", tc.src, out)
				}
			}
			// An Ask call cannot run an arbitrary installed process. A subsequent
			// Agent call on the same fixture gets ordinary external admission.
			fx.Configure = func(tc *tools.ToolContext) {
				tc.Source.AskMode = true
				tc.Source.ReadOnly = true
				tc.Turn.TurnOfferedToolNames = []string{"command"}
			}
			out, err := fx.Call(t, t.Context(), "python3 fixture.py")
			testutil.FailErr(t, "run read-only control", err)
			var denied command.ProgramOutcome
			testutil.FailErr(t, "decode read-only control", json.Unmarshal([]byte(out), &denied))
			if denied.Refusal == nil || strings.Contains(denied.Stdout, "local-fixture") || denied.StopCode == "" || runner.count() != bundled {
				t.Fatalf("read-only external execution: %s", out)
			}
			fx.Configure = func(tc *tools.ToolContext) { tc.Turn.TurnOfferedToolNames = []string{"command"} }
			out, err = fx.Call(t, t.Context(), "python3 fixture.py")
			testutil.FailErr(t, "run after mode switch", err)
			if agent := decodeOutcome(t, out); agent.Refusal != nil || agent.Status != 0 || strings.TrimSpace(agent.Stdout) != "local-fixture" || runner.count() != bundled {
				t.Fatalf("unexpected environment after mode switch: %s", out)
			}
			out, err = fx.Call(t, t.Context(), "./missing/bin/python3 fixture.py")
			testutil.FailErr(t, "run missing interpreter", err)
			var missing command.ProgramOutcome
			testutil.FailErr(t, "decode missing interpreter", json.Unmarshal([]byte(out), &missing))
			if missing.Status != 127 || missing.Refusal != nil || missing.ExecutedChildren != 1 || runner.count() != bundled {
				t.Fatalf("missing interpreter: %s", out)
			}
		})
	}
}

func TestPortablePythonReadOnlyUsesFrozenCommandEffects(t *testing.T) {
	runner := &recordingPythonRunner{}
	fx := newPythonCommandFixture(t, runner)
	classes, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "compile read-only profile effects", err)
	fx.Runtime.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{ID: "fixture", Tools: map[string]bool{"command": true}, CommandEffects: classes}}
	})
	testutil.FailErr(t, "create command working directory", os.Mkdir(filepath.Join(fx.Dir, "nested"), 0o755))
	out, err := fx.Call(t, t.Context(), "cd nested && pytest -q")
	testutil.FailErr(t, "invoke Python through read-only command", err)
	if runner.count() != 1 {
		t.Fatalf("portable runner calls = %d, want 1 (out=%s)", runner.count(), out)
	}
	got := runner.last()
	if !got.ReadOnly || got.CWD != "nested" {
		t.Fatalf("portable runner authority = read-only %v, cwd %q, want read-only nested", got.ReadOnly, got.CWD)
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
		{"protected redirect", command.PythonExecutionResponse{StopReject: &toolrejection.ToolReject{Code: "HTTP_REQUEST_FAILED", Data: map[string]any{"redirects": hops.Facts(), "redirect_secret_references": refs}}}, map[string]any{"redirects": wantHops, "redirect_secret_references": []any{refs[0]}}},
		{"outside slot", command.PythonExecutionResponse{StopReject: &toolrejection.ToolReject{Code: toolrejection.SecretReferenceOutsideSinkCode, Data: map[string]any{"secret_request_position": "json_key"}}}, map[string]any{"secret_request_position": "json_key"}},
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
			if runner.count() != 1 || out.Refusal == nil || out.Refusal.Code != tc.stop.StopReject.Code || out.Refusal.Details["python_guest"] != true {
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

type stubPythonRunner struct {
	fn func(context.Context, command.PythonExecutionRequest) (command.PythonExecutionResponse, error)
}

func (s stubPythonRunner) ExecuteCommand(ctx context.Context, req command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
	return s.fn(ctx, req)
}

type stagedFilePublication struct {
	dir       string
	published atomic.Int32
	abandoned atomic.Int32
	written   atomic.Int64
}

func (p *stagedFilePublication) Open(_ context.Context, dest commandprogram.OutputDestination) (commandprogram.StagedOutput, error) {
	return &stagedFileOutput{pub: p, target: filepath.Join(p.dir, dest.Target.Value)}, nil
}

type stagedFileOutput struct {
	pub    *stagedFilePublication
	target string
	buf    []byte
}

func (o *stagedFileOutput) Write(b []byte) (int, error) {
	o.buf = append(o.buf, b...)
	o.pub.written.Add(int64(len(b)))
	return len(b), nil
}

func (o *stagedFileOutput) Publish(context.Context) (commandprogram.OutputPublished, error) {
	o.pub.published.Add(1)
	if err := os.WriteFile(o.target, o.buf, 0o600); err != nil {
		return commandprogram.OutputPublished{}, err
	}
	return commandprogram.OutputPublished{PublishedRevision: "rev-1"}, nil
}

func (o *stagedFileOutput) Abandon(context.Context) error {
	o.pub.abandoned.Add(1)
	return nil
}

type recordedStageExecution struct {
	OperationID         string
	State               string
	StatusCode          int
	StopCode            string
	Complete            bool
	PublicationEligible bool
	EffectCertainty     string
	EvidenceKind        string
	EvidenceRef         string
	OwnerRef            string
}

func decodeProgramOutcome(t *testing.T, raw string) command.ProgramOutcome {
	t.Helper()
	var out command.ProgramOutcome
	testutil.FailErr(t, "unmarshal command.ProgramOutcome", json.Unmarshal([]byte(raw), &out))
	return out
}

func queryStageExecutions(t *testing.T, fix *programtest.Fixture) map[string]recordedStageExecution {
	t.Helper()
	rows, err := fix.Database.QueryContext(t.Context(), `
		SELECT operation_id, state, COALESCE(status_code, -1), stop_code, complete, publication_eligible,
		       effect_certainty, evidence_kind, evidence_ref, owner_ref
		FROM invocation_program_executions
		ORDER BY ordinal
	`)
	testutil.FailErr(t, "query invocation_program_executions", err)
	defer func() { testutil.FailErr(t, "close rows", rows.Close()) }()
	out := map[string]recordedStageExecution{}
	for rows.Next() {
		var rec recordedStageExecution
		var complete, pubElig int
		testutil.FailErr(t, "scan execution row", rows.Scan(
			&rec.OperationID, &rec.State, &rec.StatusCode, &rec.StopCode,
			&complete, &pubElig, &rec.EffectCertainty, &rec.EvidenceKind, &rec.EvidenceRef, &rec.OwnerRef,
		))
		rec.Complete = complete == 1
		rec.PublicationEligible = pubElig == 1
		out[rec.OperationID] = rec
	}
	testutil.FailErr(t, "rows err", rows.Err())
	return out
}

func queryProgramStatus(t *testing.T, fix *programtest.Fixture) (string, int) {
	t.Helper()
	var state string
	var status sql.NullInt64
	err := fix.Database.QueryRowContext(t.Context(), `SELECT state, status_code FROM invocation_programs ORDER BY started_at DESC LIMIT 1`).Scan(&state, &status)
	testutil.FailErr(t, "query invocation_programs", err)
	if !status.Valid {
		return state, -1
	}
	return state, int(status.Int64)
}

// wcByteCounter is a minimal native wc -c stage that records the exact byte
// count delivered to the downstream consumer and exits 0.
func wcByteCounter(received *atomic.Int64) command.NativeOperation {
	return command.NativeOperation{
		Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, _ commandprogram.OperationRequest) (command.NativePrepared, error) {
			return command.NativePrepared{
				Mode:   "default",
				Review: commandprogram.BoundArgv{Command: "wc"}.Review("wc"),
				Invoke: func(_ context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
					n, err := io.Copy(io.Discard, streams.Input)
					received.Store(n)
					if err != nil {
						return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.NoEffect}, err
					}
					_, _ = fmt.Fprintf(streams.Output, "%d\n", n)
					return toolcontract.ProducerResult{
						Status:              0,
						Terminal:            toolcontract.ProducerCompleted,
						Complete:            true,
						PublicationEligible: true,
						EffectCertainty:     toolcontract.NoEffect,
					}, nil
				},
			}, nil
		},
	}
}

func TestPythonIncompleteStreamGuardBlocksTruncatedDownstreamDelivery(t *testing.T) {
	preview := strings.Repeat("a", 65536)

	for _, tc := range []struct {
		name   string
		source string
	}{
		{name: "ordinary pipeline", source: "markdown-it large.md | wc -c"},
		{name: "explicit pipefail", source: "set -o pipefail; markdown-it large.md | wc -c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var consumerBytes atomic.Int64
			consumerBytes.Store(-1)
			fix := programtest.New(t, programtest.Options{
				Natives: func(string) map[string]command.NativeOperation {
					return map[string]command.NativeOperation{"wc": wcByteCounter(&consumerBytes)}
				},
			})
			fix.Runtime.PortablePython = stubPythonRunner{
				fn: func(_ context.Context, _ command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
					return command.PythonExecutionResponse{
						ExitCode:        0,
						Stdout:          preview,
						StdoutTruncated: true,
						ExecutionID:     "py-exec-1",
						ReceiptID:       "py-rcpt-1",
					}, nil
				},
			}

			raw, err := fix.Call(t, t.Context(), tc.source)
			testutil.FailErr(t, "call command program", err)
			outcome := decodeProgramOutcome(t, raw)
			if outcome.StopCode != string(pythonruntime.StopOutputLimitExceeded) {
				t.Fatalf("expected StopCode=%s, got outcome=%+v", pythonruntime.StopOutputLimitExceeded, outcome)
			}
			if outcome.Refusal == nil || outcome.Refusal.Code != string(pythonruntime.StopOutputLimitExceeded) {
				t.Fatalf("expected Refusal code %s, got %+v", pythonruntime.StopOutputLimitExceeded, outcome.Refusal)
			}
			if outcome.Status == 0 {
				t.Fatalf("expected nonzero aggregate status on truncated downstream, got 0")
			}
			if got := consumerBytes.Load(); got != 0 {
				t.Fatalf("downstream consumer received %d bytes, want 0 (must never deliver 65536 truncated bytes)", got)
			}

			// Verify producer, last-stage, and aggregate pipeline statuses separately.
			stages := queryStageExecutions(t, fix)
			prod := stages["markdown-it"]
			if prod.State != "failed" || prod.StatusCode != 1 || prod.StopCode != string(pythonruntime.StopOutputLimitExceeded) || prod.Complete || prod.OwnerRef != "py-rcpt-1" || prod.EvidenceKind != "bundled_python" || prod.EvidenceRef != "py-exec-1" {
				t.Fatalf("unexpected producer stage receipt: %+v", prod)
			}
			last := stages["wc"]
			if last.OperationID != "wc" || last.StopCode != "" {
				t.Fatalf("unexpected last stage wc receipt: %+v", last)
			}
			progState, progStatus := queryProgramStatus(t, fix)
			if progState == "completed" || progStatus == 0 {
				t.Fatalf("expected failed/refused aggregate program, got state=%q status=%d", progState, progStatus)
			}
		})
	}
}

func TestPythonPipelineDistinguishesOrdinaryNonzeroExitFromHostStop(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source string
	}{
		{name: "ordinary pipeline", source: "markdown-it bad.md | wc -c"},
		{name: "explicit pipefail", source: "set -o pipefail; markdown-it bad.md | wc -c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var consumerBytes atomic.Int64
			consumerBytes.Store(-1)
			fix := programtest.New(t, programtest.Options{
				Natives: func(string) map[string]command.NativeOperation {
					return map[string]command.NativeOperation{"wc": wcByteCounter(&consumerBytes)}
				},
			})
			fix.Runtime.PortablePython = stubPythonRunner{
				fn: func(_ context.Context, req command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
					_, _ = io.WriteString(req.Stdout, "partial\n")
					return command.PythonExecutionResponse{
						ExitCode:             3,
						Stdout:               "partial\n",
						StageStdoutDelivered: true,
						ExecutionID:          "py-exec-nonzero",
						ReceiptID:            "py-rcpt-nonzero",
					}, nil
				},
			}

			raw, err := fix.Call(t, t.Context(), tc.source)
			testutil.FailErr(t, "call command program", err)
			outcome := decodeProgramOutcome(t, raw)
			if outcome.StopCode != "" || outcome.Refusal != nil {
				t.Fatalf("ordinary nonzero exit must not record a host stop or refusal: %+v", outcome)
			}
			if outcome.Status != 3 {
				t.Fatalf("aggregate status = %d, want 3", outcome.Status)
			}
			if got := consumerBytes.Load(); got != 8 {
				t.Fatalf("downstream consumer received %d bytes, want 8", got)
			}
			stages := queryStageExecutions(t, fix)
			prod := stages["markdown-it"]
			if prod.State != "completed" || prod.StatusCode != 3 || prod.StopCode != "" || !prod.Complete {
				t.Fatalf("unexpected producer stage receipt for ordinary nonzero exit: %+v", prod)
			}
			last := stages["wc"]
			if last.State != "completed" || last.StatusCode != 0 || last.StopCode != "" {
				t.Fatalf("expected successful last stage wc, got %+v", last)
			}
			progState, progStatus := queryProgramStatus(t, fix)
			if progState != "completed" || progStatus != 3 {
				t.Fatalf("expected program state=completed status=3, got state=%q status=%d", progState, progStatus)
			}
		})
	}
}

func TestPythonIncompleteStreamGuardRedirectAndSubstitution(t *testing.T) {
	preview := strings.Repeat("b", 65536)

	t.Run("redirect abandons staged file", func(t *testing.T) {
		var pub *stagedFilePublication
		fix := programtest.New(t, programtest.Options{
			Publication: func(dir string) commandprogram.OutputPublication {
				pub = &stagedFilePublication{dir: dir}
				return pub
			},
		})
		fix.Runtime.PortablePython = stubPythonRunner{
			fn: func(_ context.Context, _ command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
				return command.PythonExecutionResponse{
					ExitCode:        0,
					Stdout:          preview,
					StdoutTruncated: true,
					ExecutionID:     "py-exec-redir",
					ReceiptID:       "py-rcpt-redir",
				}, nil
			},
		}

		raw, err := fix.Call(t, t.Context(), "markdown-it large.md > out.html")
		testutil.FailErr(t, "call redirect", err)
		outcome := decodeProgramOutcome(t, raw)
		if outcome.StopCode != string(pythonruntime.StopOutputLimitExceeded) {
			t.Fatalf("expected StopCode=%s on truncated redirect, got %+v", pythonruntime.StopOutputLimitExceeded, outcome)
		}
		if pub.written.Load() != 0 {
			t.Fatalf("staged redirect received %d bytes, want 0", pub.written.Load())
		}
		if pub.published.Load() != 0 || pub.abandoned.Load() == 0 {
			t.Fatalf("expected redirect to be abandoned (published=%d abandoned=%d)", pub.published.Load(), pub.abandoned.Load())
		}
		if _, statErr := os.Stat(filepath.Join(fix.Dir, "out.html")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("out.html must not exist after truncated redirect, statErr=%v", statErr)
		}
	})

	t.Run("substitution blocks truncated stdout", func(t *testing.T) {
		fix := programtest.New(t, programtest.Options{})
		fix.Runtime.PortablePython = stubPythonRunner{
			fn: func(_ context.Context, _ command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
				return command.PythonExecutionResponse{
					ExitCode:        0,
					Stdout:          preview,
					StdoutTruncated: true,
					ExecutionID:     "py-exec-subst",
					ReceiptID:       "py-rcpt-subst",
				}, nil
			},
		}

		raw, err := fix.Call(t, t.Context(), `x=$(markdown-it large.md); echo "$x"`)
		testutil.FailErr(t, "call substitution", err)
		outcome := decodeProgramOutcome(t, raw)
		if outcome.StopCode != string(pythonruntime.StopOutputLimitExceeded) {
			t.Fatalf("expected StopCode=%s on truncated substitution, got %+v", pythonruntime.StopOutputLimitExceeded, outcome)
		}
	})

	t.Run("stderr truncation blocks 2>&1 pipeline", func(t *testing.T) {
		var consumerBytes atomic.Int64
		consumerBytes.Store(-1)
		fix := programtest.New(t, programtest.Options{
			Natives: func(string) map[string]command.NativeOperation {
				return map[string]command.NativeOperation{"wc": wcByteCounter(&consumerBytes)}
			},
		})
		fix.Runtime.PortablePython = stubPythonRunner{
			fn: func(_ context.Context, _ command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
				return command.PythonExecutionResponse{
					ExitCode:        0,
					Stderr:          preview,
					StderrTruncated: true,
					ExecutionID:     "py-exec-stderr",
					ReceiptID:       "py-rcpt-stderr",
				}, nil
			},
		}

		raw, err := fix.Call(t, t.Context(), "markdown-it large.md 2>&1 | wc -c")
		testutil.FailErr(t, "call 2>&1 pipeline", err)
		outcome := decodeProgramOutcome(t, raw)
		if outcome.StopCode != string(pythonruntime.StopOutputLimitExceeded) {
			t.Fatalf("expected StopCode=%s on truncated stderr, got %+v", pythonruntime.StopOutputLimitExceeded, outcome)
		}
		if got := consumerBytes.Load(); got != 0 {
			t.Fatalf("downstream consumer received %d bytes, want 0", got)
		}
	})
}

func TestPythonIncompleteStreamGuardAllowsShortenedModelPreview(t *testing.T) {
	preview := strings.Repeat("m", 128)

	t.Run("top-level stdout preview is valid", func(t *testing.T) {
		fix := programtest.New(t, programtest.Options{})
		fix.Runtime.PortablePython = stubPythonRunner{
			fn: func(_ context.Context, _ command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
				return command.PythonExecutionResponse{
					ExitCode:        0,
					Stdout:          preview,
					StdoutTruncated: true,
					ExecutionID:     "py-exec-model",
					ReceiptID:       "py-rcpt-model",
				}, nil
			},
		}

		raw, err := fix.Call(t, t.Context(), "markdown-it large.md")
		testutil.FailErr(t, "top-level truncated preview should succeed", err)
		outcome := decodeProgramOutcome(t, raw)
		if outcome.Status != 0 || outcome.StopCode != "" || !strings.Contains(outcome.Stdout, preview) {
			t.Fatalf("expected clean top-level preview outcome, got %+v", outcome)
		}
	})

	t.Run("top-level stderr preview in pipeline does not block clean stdout", func(t *testing.T) {
		var consumerBytes atomic.Int64
		consumerBytes.Store(-1)
		fix := programtest.New(t, programtest.Options{
			Natives: func(string) map[string]command.NativeOperation {
				return map[string]command.NativeOperation{"wc": wcByteCounter(&consumerBytes)}
			},
		})
		fix.Runtime.PortablePython = stubPythonRunner{
			fn: func(_ context.Context, _ command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
				return command.PythonExecutionResponse{
					ExitCode:        0,
					Stdout:          "<p>abcd</p>\n",
					Stderr:          preview,
					StderrTruncated: true,
					ExecutionID:     "py-exec-stderr-model",
					ReceiptID:       "py-rcpt-stderr-model",
				}, nil
			},
		}

		raw, err := fix.Call(t, t.Context(), "markdown-it small.md | wc -c")
		testutil.FailErr(t, "model-only stderr truncation should not block clean stdout pipe", err)
		outcome := decodeProgramOutcome(t, raw)
		if outcome.Status != 0 || outcome.StopCode != "" {
			t.Fatalf("expected clean pipeline outcome, got %+v", outcome)
		}
		if got := consumerBytes.Load(); got != 12 {
			t.Fatalf("downstream consumer received %d bytes, want 12", got)
		}
	})
}

func TestPythonIncompleteStreamGuardPreservesGuestStopEffectsAndReceipt(t *testing.T) {
	for _, tc := range []struct {
		name          string
		certainty     toolcontract.EffectCertainty
		beforeEffect  bool
		wantCertainty string
	}{
		{
			name:          "stop after publication preserves completed effect",
			certainty:     toolcontract.EffectCompleted,
			beforeEffect:  false,
			wantCertainty: "completed",
		},
		{
			name:          "stop after uncertain HTTP preserves unknown effect",
			certainty:     toolcontract.EffectUnknown,
			beforeEffect:  false,
			wantCertainty: "unknown",
		},
		{
			name:          "pre-launch refusal preserves no effect",
			certainty:     toolcontract.NoEffect,
			beforeEffect:  true,
			wantCertainty: "none",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var consumerBytes atomic.Int64
			consumerBytes.Store(-1)
			fix := programtest.New(t, programtest.Options{
				Natives: func(string) map[string]command.NativeOperation {
					return map[string]command.NativeOperation{"wc": wcByteCounter(&consumerBytes)}
				},
			})
			fix.Runtime.PortablePython = stubPythonRunner{
				fn: func(_ context.Context, _ command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
					return command.PythonExecutionResponse{
						ExitCode:        1,
						Stdout:          strings.Repeat("x", 65536),
						StdoutTruncated: true,
						ExecutionID:     "py-exec-stop",
						ReceiptID:       "py-rcpt-stop",
						EffectCertainty: tc.certainty,
						StopReject:      &toolrejection.ToolReject{Code: string(pythonruntime.StopWorkLimitExceeded), BeforeEffect: tc.beforeEffect},
					}, nil
				},
			}

			raw, err := fix.Call(t, t.Context(), "markdown-it large.md | wc -c")
			testutil.FailErr(t, "call stopped pipeline", err)
			outcome := decodeProgramOutcome(t, raw)
			if outcome.StopCode != string(pythonruntime.StopWorkLimitExceeded) {
				t.Fatalf("expected preserved guest stop %s, got %+v", pythonruntime.StopWorkLimitExceeded, outcome)
			}
			if outcome.Refusal == nil || outcome.Refusal.Code != string(pythonruntime.StopWorkLimitExceeded) {
				t.Fatalf("expected Refusal code %s, got %+v", pythonruntime.StopWorkLimitExceeded, outcome.Refusal)
			}
			if got := consumerBytes.Load(); got != 0 {
				t.Fatalf("downstream consumer received %d bytes on stopped truncated run, want 0", got)
			}
			stages := queryStageExecutions(t, fix)
			prod := stages["markdown-it"]
			if prod.EffectCertainty != tc.wantCertainty || prod.OwnerRef != "py-rcpt-stop" || prod.StopCode != string(pythonruntime.StopWorkLimitExceeded) {
				t.Fatalf("unexpected durable producer effect certainty/receipt: %+v", prod)
			}
		})
	}
}

func TestBindPythonArgvCatalogGrammar(t *testing.T) {
	tests := []struct {
		name     string
		argv     []string
		wantMode commandprogram.PythonExecutionMode
		wantCode string
		wantScr  string
		wantMod  string
		wantArgs []string
		wantErr  string
	}{
		{
			name:     "python3 -c preserves trailing flags as script args",
			argv:     []string{"python3", "-c", "import sys; print(sys.argv)", "a", "--flag", "-m", "foo"},
			wantMode: commandprogram.PythonModeCode,
			wantCode: "import sys; print(sys.argv)",
			wantArgs: []string{"a", "--flag", "-m", "foo"},
		},
		{
			name:     "python -u -c attached code",
			argv:     []string{"python", "-u", "-cprint(1)", "x"},
			wantMode: commandprogram.PythonModeCode,
			wantCode: "print(1)",
			wantArgs: []string{"x"},
		},
		{
			name:     "python3 -m module preserves args",
			argv:     []string{"python3", "-m", "json.tool", "--sort-keys", "in.json"},
			wantMode: commandprogram.PythonModeModule,
			wantMod:  "json.tool",
			wantArgs: []string{"--sort-keys", "in.json"},
		},
		{
			name:     "python3 explicit stdin with args",
			argv:     []string{"python3", "-", "arg1", "--opt"},
			wantMode: commandprogram.PythonModeStdin,
			wantArgs: []string{"arg1", "--opt"},
		},
		{
			name:     "bare python reads stdin",
			argv:     []string{"python"},
			wantMode: commandprogram.PythonModeStdin,
		},
		{
			name:     "python3 workspace script with args",
			argv:     []string{"python3", "-B", "scripts/run.py", "--mode", "fast"},
			wantMode: commandprogram.PythonModeScript,
			wantScr:  "scripts/run.py",
			wantArgs: []string{"--mode", "fast"},
		},
		{
			name:     "python3 double-dash script starting with dash",
			argv:     []string{"python3", "--", "-weird.py", "1"},
			wantMode: commandprogram.PythonModeScript,
			wantScr:  "-weird.py",
			wantArgs: []string{"1"},
		},
		{
			name:    "missing -c value rejects",
			argv:    []string{"python3", "-c"},
			wantErr: "COMMAND_OPERAND_INVALID",
		},
		{
			name:    "missing -m value rejects",
			argv:    []string{"python3", "-m"},
			wantErr: "COMMAND_OPERAND_INVALID",
		},
		{
			name:    "unsupported option flags bundled rejection",
			argv:    []string{"python3", "--bogus"},
			wantErr: "UNSUPPORTED_BUNDLED_OPTION",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := command.BindPythonArgv(tc.argv)
			if tc.wantErr == "UNSUPPORTED_BUNDLED_OPTION" {
				testutil.FailErr(t, "BindPythonArgv", err)
				if !got.HasUnsupportedBundledOption || got.UnsupportedOption != "--bogus" {
					t.Fatalf("expected HasUnsupportedBundledOption=true for --bogus, got %+v", got)
				}
				return
			}
			if tc.wantErr != "" {
				reject := toolrejection.AsToolReject(err)
				if reject == nil || reject.Code != tc.wantErr {
					t.Fatalf("expected rejection %s, got %v", tc.wantErr, err)
				}
				return
			}
			testutil.FailErr(t, "BindPythonArgv", err)
			if got.Mode != tc.wantMode || got.Code != tc.wantCode || got.Script != tc.wantScr || got.Module != tc.wantMod || !slices.Equal(got.Args, tc.wantArgs) {
				t.Fatalf("BindPythonArgv(%v) = %+v, want mode=%s code=%q script=%q mod=%q args=%v",
					tc.argv, got, tc.wantMode, tc.wantCode, tc.wantScr, tc.wantMod, tc.wantArgs)
			}
		})
	}
}

func TestPythonStageStreamingCompleteDeliveryWithTruncatedPreviewSucceeds(t *testing.T) {
	const wantBytes = 80008
	payload := "<p>" + strings.Repeat("a", 80000) + "</p>\n"
	if len(payload) != wantBytes {
		t.Fatalf("payload length = %d, want %d", len(payload), wantBytes)
	}

	var consumerBytes atomic.Int64
	fix := programtest.New(t, programtest.Options{
		Natives: func(string) map[string]command.NativeOperation {
			return map[string]command.NativeOperation{"wc": wcByteCounter(&consumerBytes)}
		},
	})
	fix.Runtime.PortablePython = stubPythonRunner{
		fn: func(_ context.Context, req command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
			n, err := io.WriteString(req.Stdout, payload)
			if err != nil || n != len(payload) {
				return command.PythonExecutionResponse{StageStdoutErr: err}, nil
			}
			return command.PythonExecutionResponse{
				ExitCode:             0,
				Stdout:               payload[:65536],
				StdoutTruncated:      true,
				StageStdoutDelivered: true,
				ExecutionID:          "py-exec-80008",
				ReceiptID:            "py-rcpt-80008",
			}, nil
		},
	}

	_, err := fix.Call(t, t.Context(), "markdown-it large.md | wc -c")
	testutil.FailErr(t, "streaming stage with truncated model preview must succeed", err)
	if got := consumerBytes.Load(); got != wantBytes {
		t.Fatalf("downstream consumer received %d bytes, want %d", got, wantBytes)
	}
	stages := queryStageExecutions(t, fix)
	if prod := stages["markdown-it"]; prod.State != "completed" || prod.StatusCode != 0 || !prod.Complete || prod.OwnerRef != "py-rcpt-80008" {
		t.Fatalf("unexpected producer receipt: %+v", prod)
	}
	if progState, progStatus := queryProgramStatus(t, fix); progState != "completed" || progStatus != 0 {
		t.Fatalf("expected program state=completed status=0, got state=%q status=%d", progState, progStatus)
	}
}

func TestPythonStageEarlyConsumerCloseHeadAndBinaryRedirectAndSubstitution(t *testing.T) {
	t.Run("early successful head recognizes native consumer closure", func(t *testing.T) {
		var sawConsumerClosed atomic.Bool
		fix := programtest.New(t, programtest.Options{
			Natives: func(string) map[string]command.NativeOperation {
				return map[string]command.NativeOperation{"head": firstLineOperation()}
			},
		})
		fix.Runtime.PortablePython = stubPythonRunner{
			fn: func(_ context.Context, req command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
				// Write many lines until downstream head closes the pipe.
				for i := 0; i < 10000; i++ {
					if _, err := io.WriteString(req.Stdout, "line-of-output-from-python\n"); err != nil {
						if errors.Is(err, commandprogram.ErrConsumerClosed) {
							sawConsumerClosed.Store(true)
						}
						return command.PythonExecutionResponse{
							ExitCode:       141,
							StageStdoutErr: err,
							ExecutionID:    "py-exec-head",
							ReceiptID:      "py-rcpt-head",
						}, nil
					}
				}
				return command.PythonExecutionResponse{ExitCode: 0, StageStdoutDelivered: true}, nil
			},
		}

		out, err := fix.Call(t, t.Context(), "markdown-it big.md | head -n 1")
		testutil.FailErr(t, "pipeline with early head closure should succeed", err)
		if !strings.Contains(out, "line-of-output-from-python") {
			t.Fatalf("expected first line in output, got %q", out)
		}
		if !sawConsumerClosed.Load() {
			t.Log("producer finished before head closed pipe (small buffer); pipeline still succeeded cleanly")
		}
		progState, progStatus := queryProgramStatus(t, fix)
		if progState != "completed" || progStatus != 0 {
			t.Fatalf("expected program state=completed status=0, got state=%q status=%d", progState, progStatus)
		}
	})

	t.Run("binary payload to file redirect and stderr redirect", func(t *testing.T) {
		wantBin := []byte{0x00, 0x01, 0xff, 0xfe, 0x00, 'o', 'k', 0x80, '\n'}
		wantErr := "diagnostic line\n"
		var pub *stagedFilePublication
		fix := programtest.New(t, programtest.Options{
			Publication: func(dir string) commandprogram.OutputPublication {
				pub = &stagedFilePublication{dir: dir}
				return pub
			},
		})
		fix.Runtime.PortablePython = stubPythonRunner{
			fn: func(_ context.Context, req command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
				if _, err := req.Stdout.Write(wantBin); err != nil {
					return command.PythonExecutionResponse{StageStdoutErr: err}, nil
				}
				if _, err := io.WriteString(req.Stderr, wantErr); err != nil {
					return command.PythonExecutionResponse{StageStderrErr: err}, nil
				}
				return command.PythonExecutionResponse{
					ExitCode:             0,
					StageStdoutDelivered: true,
					StageStderrDelivered: true,
					ExecutionID:          "py-exec-bin",
					ReceiptID:            "py-rcpt-bin",
				}, nil
			},
		}

		_, err := fix.Call(t, t.Context(), "markdown-it in.md > out.bin 2> err.txt")
		testutil.FailErr(t, "binary redirect should succeed", err)
		gotBin, err := os.ReadFile(filepath.Join(fix.Dir, "out.bin"))
		testutil.FailErr(t, "read out.bin", err)
		if !bytes.Equal(gotBin, wantBin) {
			t.Fatalf("out.bin = %x, want %x", gotBin, wantBin)
		}
		gotErr, err := os.ReadFile(filepath.Join(fix.Dir, "err.txt"))
		testutil.FailErr(t, "read err.txt", err)
		if string(gotErr) != wantErr {
			t.Fatalf("err.txt = %q, want %q", string(gotErr), wantErr)
		}
	})

	t.Run("command substitution strips trailing newlines", func(t *testing.T) {
		var sawArg string
		fix := programtest.New(t, programtest.Options{
			Natives: func(string) map[string]command.NativeOperation {
				return map[string]command.NativeOperation{
					"echo": {
						Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, req commandprogram.OperationRequest) (command.NativePrepared, error) {
							args := req.Argv.Values()[1:]
							return command.NativePrepared{
								Mode:   "default",
								Review: commandprogram.BoundArgv{Command: "echo"}.Review("echo"),
								Invoke: func(_ context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
									sawArg = strings.Join(args, " ")
									_, _ = io.WriteString(streams.Output, sawArg+"\n")
									return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.NoEffect}, nil
								},
							}, nil
						},
					},
				}
			},
		})
		fix.Runtime.PortablePython = stubPythonRunner{
			fn: func(_ context.Context, req command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
				_, _ = io.WriteString(req.Stdout, "value\n\n\n")
				return command.PythonExecutionResponse{
					ExitCode:             0,
					StageStdoutDelivered: true,
					ExecutionID:          "py-exec-subst-nl",
					ReceiptID:            "py-rcpt-subst-nl",
				}, nil
			},
		}

		out, err := fix.Call(t, t.Context(), `v=$(markdown-it in.md); echo "[$v]"`)
		testutil.FailErr(t, "substitution should succeed", err)
		if sawArg != "[value]" || !strings.Contains(out, "[value]") {
			t.Fatalf("expected newline-stripped substitution [value], got arg=%q out=%q", sawArg, out)
		}
	})
}

func TestPythonNativeOperationBindsCwdEnvHeredocAndDataPipe(t *testing.T) {
	dir := t.TempDir()
	subDir := filepath.Join(dir, "sub")
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(subDir, 0o700))
	testutil.FailErr(t, "write helper.py", os.WriteFile(filepath.Join(subDir, "helper.py"), []byte("print('hi')\n"), 0o600))

	var seen []command.PythonExecutionRequest
	var seenStdin []string
	runner := stubPythonRunner{
		fn: func(_ context.Context, req command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
			data, _ := io.ReadAll(req.Stdin)
			seen = append(seen, req)
			seenStdin = append(seenStdin, string(data))
			_, _ = io.WriteString(req.Stdout, "ok\n")
			return command.PythonExecutionResponse{
				ExitCode:             0,
				StageStdoutDelivered: true,
				ExecutionID:          "py-exec-bind",
				ReceiptID:            "py-rcpt-bind",
			}, nil
		},
	}

	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-bind"
	tc.Identity.ToolCallID = "call-bind"
	tc.Source.ActiveRootID = "root-1"
	tc.Source.Roots = []projectroot.RootRef{{ID: "root-1", Label: "repo", Path: dir}}

	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "sub")
	testutil.FailErr(t, "new program paths", err)

	py3Op := command.NewPythonNativeOperation(toolcontract.CommandSpecification{Name: "python3"}, runner, nil)
	pyOp := command.NewPythonNativeOperation(toolcontract.CommandSpecification{Name: "python"}, runner, nil)

	// 1. Heredoc containing source into python3 with per-stage cwd and frame env.
	req1 := commandprogram.OperationRequest{
		OperationID: "python3",
		Argv:        commandprogram.Fields{{Value: "python3"}},
		Environment: []string{"FOO=bar"},
		Invocation: toolcontract.OperationInvocation{
			Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-1", ExecutionID: "stage-1"},
		},
	}
	prep1, err := py3Op.Prepare(t.Context(), paths, nil, req1)
	testutil.FailErr(t, "prepare heredoc python3", err)
	var out1 bytes.Buffer
	res1, err := prep1.Invoke(t.Context(), tc, commandprogram.Streams{
		Input:  io.NopCloser(strings.NewReader("print('from-heredoc')\n")),
		Output: &out1,
		Error:  io.Discard,
	})
	testutil.FailErr(t, "invoke heredoc python3", err)
	if res1.Status != 0 || out1.String() != "ok\n" {
		t.Fatalf("unexpected heredoc result: %+v out=%q", res1, out1.String())
	}

	// 2. Data pipe into python -c with trailing argv.
	req2 := commandprogram.OperationRequest{
		OperationID: "python",
		Argv:        commandprogram.Fields{{Value: "python"}, {Value: "-c"}, {Value: "import sys; print(sys.stdin.read())"}, {Value: "arg1"}},
		Invocation: toolcontract.OperationInvocation{
			Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-1", ExecutionID: "stage-2"},
		},
	}
	prep2, err := pyOp.Prepare(t.Context(), paths, nil, req2)
	testutil.FailErr(t, "prepare data-pipe python -c", err)
	var out2 bytes.Buffer
	res2, err := prep2.Invoke(t.Context(), tc, commandprogram.Streams{
		Input:  io.NopCloser(strings.NewReader("data-payload")),
		Output: &out2,
		Error:  io.Discard,
	})
	testutil.FailErr(t, "invoke data-pipe python -c", err)
	if res2.Status != 0 || out2.String() != "ok\n" {
		t.Fatalf("unexpected data-pipe result: %+v out=%q", res2, out2.String())
	}

	// 3. Relative script resolved against per-stage cwd (sub/helper.py).
	req3 := commandprogram.OperationRequest{
		OperationID: "python3",
		Argv:        commandprogram.Fields{{Value: "python3"}, {Value: "helper.py"}, {Value: "--flag"}},
		Invocation: toolcontract.OperationInvocation{
			Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-1", ExecutionID: "stage-3"},
		},
	}
	prep3, err := py3Op.Prepare(t.Context(), paths, nil, req3)
	testutil.FailErr(t, "prepare script python3", err)
	var out3 bytes.Buffer
	_, err = prep3.Invoke(t.Context(), tc, commandprogram.Streams{
		Input:  commandprogram.NullInput(),
		Output: &out3,
		Error:  io.Discard,
	})
	testutil.FailErr(t, "invoke script python3", err)

	if len(seen) != 3 {
		t.Fatalf("expected 3 python invocations, got %d", len(seen))
	}
	if seen[0].CommandName != "python3" || seen[0].Mode != pythonruntime.ModeStdin || seen[0].CWD != "sub" || seen[0].Env["FOO"] != "bar" {
		t.Fatalf("heredoc invocation mismatch: %+v", seen[0])
	}
	if !strings.Contains(seenStdin[0], "print('from-heredoc')") {
		t.Fatalf("heredoc stdin = %q, want source", seenStdin[0])
	}
	if seen[1].CommandName != "python" || seen[1].Mode != pythonruntime.ModeCode || seen[1].Code != "import sys; print(sys.stdin.read())" || !slices.Equal(seen[1].Args, []string{"arg1"}) {
		t.Fatalf("data pipe -c invocation mismatch: %+v", seen[1])
	}
	if seenStdin[1] != "data-payload" {
		t.Fatalf("data pipe stdin = %q, want %q", seenStdin[1], "data-payload")
	}
	if seen[2].Mode != pythonruntime.ModeScript || !strings.HasSuffix(seen[2].Script, filepath.Join("sub", "helper.py")) || !slices.Equal(seen[2].Args, []string{"--flag"}) {
		t.Fatalf("script invocation mismatch: %+v", seen[2])
	}
	if seen[0].ProgramID != "prog-1" || seen[0].StageExecutionID != "stage-1" || seen[1].StageExecutionID != "stage-2" || seen[2].StageExecutionID != "stage-3" {
		t.Fatalf("expected distinct stage execution attribution, got %+v", seen)
	}
}

type partialFailWriter struct {
	writes atomic.Int32
	prefix []byte
	err    error
}

func (w *partialFailWriter) Write(p []byte) (int, error) {
	w.writes.Add(1)
	take := min(len(p), 3)
	w.prefix = append(w.prefix, p[:take]...)
	return take, w.err
}

func TestPythonStageNeverDoubleWritesOnPartialWriteError(t *testing.T) {
	dir := t.TempDir()
	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-nodbl"
	tc.Identity.ToolCallID = "call-nodbl"
	tc.Source.ActiveRootID = "root-1"
	tc.Source.Roots = []projectroot.RootRef{{ID: "root-1", Label: "repo", Path: dir}}
	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
	testutil.FailErr(t, "new program paths", err)

	for _, tcCase := range []struct {
		name     string
		onStderr bool
		stopCode string
	}{
		{name: "stdout partial write error without stop", onStderr: false, stopCode: ""},
		{name: "stderr partial write error without stop", onStderr: true, stopCode: ""},
		{name: "stdout partial write error preserves guest stop", onStderr: false, stopCode: string(pythonruntime.StopWorkLimitExceeded)},
		{name: "stderr partial write error preserves guest stop", onStderr: true, stopCode: string(pythonruntime.StopWorkLimitExceeded)},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			var stop *toolrejection.ToolReject
			if tcCase.stopCode != "" {
				stop = &toolrejection.ToolReject{Code: tcCase.stopCode}
			}
			sinkErr := errors.New("downstream broken after prefix")
			fw := &partialFailWriter{err: sinkErr}
			runner := stubPythonRunner{
				fn: func(_ context.Context, req command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
					if tcCase.onStderr {
						_, werr := io.WriteString(req.Stderr, "stderr-prefix-data")
						return command.PythonExecutionResponse{
							ExitCode:        1,
							Stderr:          "stderr-prefix-data",
							StageStderrUsed: true,
							StageStderrErr:  werr,
							ExecutionID:     "py-exec-nodbl",
							ReceiptID:       "py-rcpt-nodbl",
							StopReject:      stop,
						}, nil
					}
					_, werr := io.WriteString(req.Stdout, "stdout-prefix-data")
					return command.PythonExecutionResponse{
						ExitCode:        1,
						Stdout:          "stdout-prefix-data",
						StageStdoutUsed: true,
						StageStdoutErr:  werr,
						ExecutionID:     "py-exec-nodbl",
						ReceiptID:       "py-rcpt-nodbl",
						StopReject:      stop,
					}, nil
				},
			}
			op := command.NewPythonNativeOperation(toolcontract.CommandSpecification{Name: "python3"}, runner, nil)
			prep, err := op.Prepare(t.Context(), paths, nil, commandprogram.OperationRequest{
				OperationID: "python3",
				Argv:        commandprogram.Fields{{Value: "python3"}, {Value: "-c"}, {Value: "print('x')"}},
				Invocation:  toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ProgramID: "p-nodbl", ExecutionID: "s-nodbl"}},
			})
			testutil.FailErr(t, "prepare", err)

			streams := commandprogram.Streams{Input: commandprogram.NullInput(), Output: io.Discard, Error: io.Discard}
			if tcCase.onStderr {
				streams.Error = fw
			} else {
				streams.Output = fw
			}
			res, invokeErr := prep.Invoke(t.Context(), tc, streams)
			if fw.writes.Load() != 1 {
				t.Fatalf("sink write count = %d, want 1 (must never double-write preview after partial failure)", fw.writes.Load())
			}
			if res.Evidence.OwnerRef != "py-rcpt-nodbl" || res.Evidence.EvidenceRef != "py-exec-nodbl" {
				t.Fatalf("receipt/execution evidence not preserved: %+v", res.Evidence)
			}
			if tcCase.stopCode != "" {
				reject := toolrejection.AsToolReject(invokeErr)
				if reject == nil || reject.Code != tcCase.stopCode {
					t.Fatalf("expected preserved guest stop %s, got %v", tcCase.stopCode, invokeErr)
				}
			} else if !errors.Is(invokeErr, sinkErr) {
				t.Fatalf("expected sink error %v, got %v", sinkErr, invokeErr)
			}
		})
	}
}

func TestPC01BindPythonArgvAndRuntimeParsing(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		argv      []string
		wantMode  commandprogram.PythonExecutionMode
		wantVer   bool
		wantHelp  bool
		wantUnsup bool
		wantVal   string
		wantArgs  []string
	}{
		{name: "inline code", argv: []string{"python3", "-c", "print(1)", "a"}, wantMode: commandprogram.PythonModeCode, wantVal: "print(1)", wantArgs: []string{"a"}},
		{name: "stdin dash", argv: []string{"python", "-", "x"}, wantMode: commandprogram.PythonModeStdin, wantArgs: []string{"x"}},
		{name: "bare stdin", argv: []string{"python3"}, wantMode: commandprogram.PythonModeStdin},
		{name: "module", argv: []string{"python3", "-m", "http.server", "8000"}, wantMode: commandprogram.PythonModeModule, wantVal: "http.server", wantArgs: []string{"8000"}},
		{name: "extensionless script after options", argv: []string{"python3", "-u", "-B", "bin/check", "--flag"}, wantMode: commandprogram.PythonModeScript, wantVal: "bin/check", wantArgs: []string{"--flag"}},
		{name: "script after CPython -W option", argv: []string{"python3", "-W", "ignore", "app.py", "arg"}, wantMode: commandprogram.PythonModeScript, wantVal: "app.py", wantUnsup: true, wantArgs: []string{"arg"}},
		{name: "module after CPython -X option", argv: []string{"python3", "-X", "utf8", "-m", "pkg.mod"}, wantMode: commandprogram.PythonModeModule, wantVal: "pkg.mod", wantUnsup: true},
		{name: "version short", argv: []string{"python3", "-V"}, wantVer: true},
		{name: "version long", argv: []string{"python", "--version"}, wantVer: true},
		{name: "version verbose", argv: []string{"python3", "-VV"}, wantVer: true},
		{name: "help", argv: []string{"python3", "--help"}, wantHelp: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bound, err := command.BindPythonArgv(tc.argv)
			testutil.FailErr(t, "BindPythonArgv", err)
			if bound.Mode != tc.wantMode || bound.Version != tc.wantVer || bound.Help != tc.wantHelp || bound.HasUnsupportedBundledOption != tc.wantUnsup {
				t.Fatalf("BindPythonArgv(%v) = %+v", tc.argv, bound)
			}
			gotVal := bound.Code + bound.Script + bound.Module
			if gotVal != tc.wantVal {
				t.Fatalf("operand = %q, want %q", gotVal, tc.wantVal)
			}
			if len(tc.wantArgs) > 0 && strings.Join(bound.Args, ",") != strings.Join(tc.wantArgs, ",") {
				t.Fatalf("args = %v, want %v", bound.Args, tc.wantArgs)
			}
		})
	}

	for _, valid := range []string{"", "auto", "bundled", "path"} {
		if _, err := command.ParsePythonRuntime(valid); err != nil {
			t.Fatalf("ParsePythonRuntime(%q) unexpected error: %v", valid, err)
		}
	}
	if _, err := command.ParsePythonRuntime("invalid"); err == nil {
		t.Fatal("ParsePythonRuntime(invalid) expected error")
	}

	// Interpreter flags recorded vs flag-shaped program args preserved verbatim.
	flagCases := []struct {
		argv      []string
		wantFlags []string
		wantArgs  []string
	}{
		{argv: []string{"python3", "-O", "-c", "print(1)"}, wantFlags: []string{"-O"}},
		{argv: []string{"python3", "-OO", "-c", "print(1)"}, wantFlags: []string{"-O", "-O"}},
		{argv: []string{"python3", "-uO", "-c", "print(1)", "-O"}, wantFlags: []string{"-u", "-O"}, wantArgs: []string{"-O"}},
		{argv: []string{"python3", "-u", "bin/check", "-O", "--flag"}, wantFlags: []string{"-u"}, wantArgs: []string{"-O", "--flag"}},
	}
	for _, fc := range flagCases {
		bound, err := command.BindPythonArgv(fc.argv)
		testutil.FailErr(t, "BindPythonArgv flags", err)
		if strings.Join(bound.InterpreterFlags, ",") != strings.Join(fc.wantFlags, ",") {
			t.Fatalf("BindPythonArgv(%v).InterpreterFlags = %v, want %v", fc.argv, bound.InterpreterFlags, fc.wantFlags)
		}
		if strings.Join(bound.Args, ",") != strings.Join(fc.wantArgs, ",") {
			t.Fatalf("BindPythonArgv(%v).Args = %v, want %v", fc.argv, bound.Args, fc.wantArgs)
		}
	}
}

func TestPythonCommandSettlementDerivesDeterministicReceiptAndPreservesParent(t *testing.T) {
	t.Run("two concurrent stages completing in either order derive deterministic receipt on command envelope", func(t *testing.T) {
		runOrder := func(firstStageFinishesFirst bool) (string, []guidance.PythonStageRuntimeFact) {
			t.Helper()
			callOut := &tools.ToolInvocationOut{}
			fix := programtest.New(t, programtest.Options{})
			fix.Configure = func(tc *tools.ToolContext) {
				tc.Effects.Out = callOut
			}
			stage1Done := make(chan struct{})
			stage2Done := make(chan struct{})
			fix.Runtime.PortablePython = stubPythonRunner{
				fn: func(ctx context.Context, req command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
					isFirst := len(req.Args) > 0 && req.Args[0] == "first.md"
					if firstStageFinishesFirst {
						if !isFirst {
							select {
							case <-stage1Done:
							case <-ctx.Done():
								return command.PythonExecutionResponse{}, ctx.Err()
							}
						}
					} else if isFirst {
						select {
						case <-stage2Done:
						case <-ctx.Done():
							return command.PythonExecutionResponse{}, ctx.Err()
						}
					}
					rcpt := "rcpt-second"
					execID := "exec-second"
					if isFirst {
						rcpt = "rcpt-first"
						execID = "exec-first"
					}
					if req.ToolCtx.Effects.Out != nil {
						req.ToolCtx.Effects.Out.WithLock(func(o *tools.ToolInvocationOut) {
							o.Facts = o.Facts.WithPythonStageRuntimes(guidance.PythonStageRuntimeFact{
								Command:          req.CommandName,
								InitiatingTool:   req.InitiatingTool,
								ProgramID:        req.ProgramID,
								StageExecutionID: req.StageExecutionID,
								RuntimeKind:      "bundled",
								ExecutionID:      execID,
								ReceiptID:        rcpt,
								CleanCompletion:  true,
							})
						})
					}
					if isFirst {
						close(stage1Done)
					} else {
						close(stage2Done)
					}
					return command.PythonExecutionResponse{
						ExitCode:             0,
						StageStdoutUsed:      true,
						StageStdoutDelivered: true,
						ExecutionID:          execID,
						ReceiptID:            rcpt,
					}, nil
				},
			}
			raw, err := fix.Call(t, t.Context(), "markdown-it first.md | markdown-it second.md")
			testutil.FailErr(t, "concurrent pipeline", err)
			var outcome command.ProgramOutcome
			testutil.FailErr(t, "unmarshal outcome", json.Unmarshal([]byte(raw), &outcome))
			if len(outcome.PythonRuntimes) != 2 {
				t.Fatalf("expected 2 stage runtime facts, got %+v", outcome.PythonRuntimes)
			}
			// Must be deterministically sorted by StageExecutionID and pick the first sorted ReceiptID.
			if outcome.PythonRuntimes[0].StageExecutionID >= outcome.PythonRuntimes[1].StageExecutionID {
				t.Fatalf("expected sorted PythonRuntimes by StageExecutionID, got %+v", outcome.PythonRuntimes)
			}
			if callOut.PythonReceiptID != outcome.PythonRuntimes[0].ReceiptID {
				t.Fatalf("command envelope PythonReceiptID = %q, want first sorted stage receipt %q",
					callOut.PythonReceiptID, outcome.PythonRuntimes[0].ReceiptID)
			}
			return callOut.PythonReceiptID, outcome.PythonRuntimes
		}

		rcptA, factsA := runOrder(true)
		rcptB, factsB := runOrder(false)
		if rcptA == "" || rcptB == "" || len(factsA) != 2 || len(factsB) != 2 {
			t.Fatalf("unexpected deterministic settlement outputs: A=(%q, %d) B=(%q, %d)", rcptA, len(factsA), rcptB, len(factsB))
		}
	})

	t.Run("preserves existing parent PythonReceiptID and captures failed nested stage receipt", func(t *testing.T) {
		parentOut := &tools.ToolInvocationOut{PythonReceiptID: "existing-parent-rcpt"}
		fix := programtest.New(t, programtest.Options{})
		fix.Configure = func(tc *tools.ToolContext) {
			tc.Effects.Out = parentOut
		}
		fix.Runtime.PortablePython = stubPythonRunner{
			fn: func(_ context.Context, req command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
				if req.ToolCtx.Effects.Out != nil {
					req.ToolCtx.Effects.Out.WithLock(func(o *tools.ToolInvocationOut) {
						o.Facts = o.Facts.WithPythonStageRuntimes(guidance.PythonStageRuntimeFact{
							Command:          req.CommandName,
							InitiatingTool:   req.InitiatingTool,
							ProgramID:        req.ProgramID,
							StageExecutionID: req.StageExecutionID,
							RuntimeKind:      "bundled",
							ExecutionID:      "exec-failed-subst",
							ReceiptID:        "rcpt-failed-subst",
							ExitCode:         1,
							StopCode:         "PYTHON_WORK_LIMIT_EXCEEDED",
						})
					})
				}
				return command.PythonExecutionResponse{
					ExitCode:    1,
					ExecutionID: "exec-failed-subst",
					ReceiptID:   "rcpt-failed-subst",
					StopReject:  &toolrejection.ToolReject{Code: string(pythonruntime.StopWorkLimitExceeded)},
				}, nil
			},
		}
		raw, err := fix.Call(t, t.Context(), "x=$(markdown-it bad.md)")
		testutil.FailErr(t, "nested failed stage", err)
		var outcome command.ProgramOutcome
		testutil.FailErr(t, "unmarshal outcome", json.Unmarshal([]byte(raw), &outcome))
		if parentOut.PythonReceiptID != "existing-parent-rcpt" {
			t.Fatalf("existing parent PythonReceiptID overwritten: got %q", parentOut.PythonReceiptID)
		}
		if len(outcome.PythonRuntimes) != 1 || outcome.PythonRuntimes[0].ReceiptID != "rcpt-failed-subst" || outcome.PythonRuntimes[0].StopCode != "PYTHON_WORK_LIMIT_EXCEEDED" {
			t.Fatalf("failed nested stage runtime fact not preserved: %+v", outcome.PythonRuntimes)
		}
	})
}
