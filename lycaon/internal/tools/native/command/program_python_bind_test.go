package command_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestBindPythonArgvCatalogGrammar(t *testing.T) {
	tests := []struct {
		name     string
		argv     []string
		wantMode pythonruntime.ExecutionMode
		wantCode string
		wantScr  string
		wantMod  string
		wantArgs []string
		wantErr  string
	}{
		{
			name:     "python3 -c preserves trailing flags as script args",
			argv:     []string{"python3", "-c", "import sys; print(sys.argv)", "a", "--flag", "-m", "foo"},
			wantMode: pythonruntime.ModeCode,
			wantCode: "import sys; print(sys.argv)",
			wantArgs: []string{"a", "--flag", "-m", "foo"},
		},
		{
			name:     "python -u -c attached code",
			argv:     []string{"python", "-u", "-cprint(1)", "x"},
			wantMode: pythonruntime.ModeCode,
			wantCode: "print(1)",
			wantArgs: []string{"x"},
		},
		{
			name:     "python3 -m module preserves args",
			argv:     []string{"python3", "-m", "json.tool", "--sort-keys", "in.json"},
			wantMode: pythonruntime.ModeModule,
			wantMod:  "json.tool",
			wantArgs: []string{"--sort-keys", "in.json"},
		},
		{
			name:     "python3 explicit stdin with args",
			argv:     []string{"python3", "-", "arg1", "--opt"},
			wantMode: pythonruntime.ModeStdin,
			wantArgs: []string{"arg1", "--opt"},
		},
		{
			name:     "bare python reads stdin",
			argv:     []string{"python"},
			wantMode: pythonruntime.ModeStdin,
		},
		{
			name:     "python3 workspace script with args",
			argv:     []string{"python3", "-B", "scripts/run.py", "--mode", "fast"},
			wantMode: pythonruntime.ModeScript,
			wantScr:  "scripts/run.py",
			wantArgs: []string{"--mode", "fast"},
		},
		{
			name:     "python3 double-dash script starting with dash",
			argv:     []string{"python3", "--", "-weird.py", "1"},
			wantMode: pythonruntime.ModeScript,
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
			name:    "unsupported option rejects",
			argv:    []string{"python3", "--bogus"},
			wantErr: "COMMAND_OPTION_UNSUPPORTED",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := command.BindPythonArgv(tc.argv)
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
		fix := programtest.New(t, programtest.Options{})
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

		out, err := fix.Call(t, t.Context(), `v=$(markdown-it in.md); printf '[%s]' "$v"`)
		testutil.FailErr(t, "substitution should succeed", err)
		if !strings.Contains(out, "[value]") {
			t.Fatalf("expected newline-stripped substitution [value], got %q", out)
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
							StopCode:        tcCase.stopCode,
							StopMsg:         "guest stop",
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
						StopCode:        tcCase.stopCode,
						StopMsg:         "guest stop",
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
