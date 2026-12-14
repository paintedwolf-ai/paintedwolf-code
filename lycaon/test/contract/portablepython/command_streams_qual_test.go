package portablepython

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonhttp"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func newCommandStreamsBoundary(t *testing.T) *sandbox.Boundary {
	t.Helper()
	effects, err := toolcontract.NewCommandEffects(
		toolcontract.CommandReadOnly,
		toolcontract.CommandMutation,
		toolcontract.CommandNetworkEgress,
	)
	testutil.FailErr(t, "build command effects", err)
	profiles := []sandbox.ToolProfile{
		{
			ID:             "fixture",
			Tools:          map[string]bool{"command": true, "python": true},
			CommandEffects: effects,
		},
		{
			ID:             toolprofiles.DefaultToolProfileID,
			Tools:          map[string]bool{"command": true, "python": true, "http_request": true},
			CommandEffects: effects,
		},
	}
	return sandbox.NewBoundary(sandbox.Config{}, profiles)
}

func commandStreamsToolContext(dir, scratch, agent, sessionID, callID string) (tools.ToolContext, *tools.ToolInvocationOut) {
	out := &tools.ToolInvocationOut{}
	var tc tools.ToolContext
	tc.Identity.SessionID = sessionID
	tc.Identity.ToolCallID = callID
	tc.Identity.Agent = agent
	tc.Identity.ProjectID = "proj-1"
	tc.Source.ActiveRootID = "root-1"
	tc.Source.Roots = []projectroot.RootRef{{ID: "root-1", Label: "repo", Path: dir, IsPrimary: true}}
	tc.Host.SessionScratchDir = scratch
	tc.Effects.Out = out
	return tc, out
}

func qualBytesProducerStage(name string, payload []byte) command.NativeOperation {
	return command.NativeOperation{
		Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, _ commandprogram.OperationRequest) (command.NativePrepared, error) {
			return command.NativePrepared{
				Mode:   "default",
				Review: commandprogram.BoundArgv{Command: name}.Review(name),
				Invoke: func(_ context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
					if _, err := streams.Output.Write(payload); err != nil {
						return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.NoEffect}, err
					}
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

func qualWCStage(received *atomic.Int64, captured *bytes.Buffer) command.NativeOperation {
	return command.NativeOperation{
		Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, _ commandprogram.OperationRequest) (command.NativePrepared, error) {
			return command.NativePrepared{
				Mode:   "default",
				Review: commandprogram.BoundArgv{Command: "wc"}.Review("wc"),
				Invoke: func(_ context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
					dst := io.Discard
					if captured != nil {
						dst = captured
					}
					n, err := io.Copy(dst, streams.Input)
					if err != nil {
						return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.NoEffect}, err
					}
					if received != nil {
						received.Store(n)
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

type qualByteCounterWriter struct{ n *int64 }

func (b qualByteCounterWriter) Write(p []byte) (int, error) {
	*b.n += int64(len(p))
	return len(p), nil
}

func TestNativeQual_CommandPythonStreams(t *testing.T) {
	svc := newNativeQualService(t, t.TempDir())
	boundary := newCommandStreamsBoundary(t)
	runner := toolhost.NewPortablePythonRunner(svc, boundary, new(toolexecution.Secrets), pythonhttp.HTTPAuthority{})

	t.Run("markdown-it upstream pipe EOF produces exact 12 bytes HTML without fuel loop", func(t *testing.T) {
		var received atomic.Int64
		var captured bytes.Buffer
		fix := programtest.New(t, programtest.Options{
			Natives: func(string) map[string]command.NativeOperation {
				return map[string]command.NativeOperation{
					"printf": qualBytesProducerStage("printf", []byte("abcd\n")),
					"wc":     qualWCStage(&received, &captured),
				}
			},
		})
		fix.Runtime.PortablePython = runner

		raw, err := fix.Call(t, t.Context(), "printf 'abcd\\n' | markdown-it | wc -c")
		testutil.FailErr(t, "markdown-it upstream pipe pipeline", err)
		var outcome command.ProgramOutcome
		testutil.FailErr(t, "unmarshal outcome", json.Unmarshal([]byte(raw), &outcome))
		if outcome.Status != 0 || outcome.StopCode != "" {
			t.Fatalf("unexpected outcome: %+v", outcome)
		}
		if got := received.Load(); got != 12 {
			t.Fatalf("downstream wc received %d bytes (%q), want 12 bytes (<p>abcd</p>\\n)", got, captured.String())
		}
		if captured.String() != "<p>abcd</p>\n" {
			t.Fatalf("markdown-it HTML = %q, want %q", captured.String(), "<p>abcd</p>\n")
		}
		if len(outcome.PythonRuntimes) != 1 || outcome.PythonRuntimes[0].RuntimeKind != "bundled" || outcome.PythonRuntimes[0].Command != "markdown-it" {
			t.Fatalf("expected bundled markdown-it runtime fact on outcome, got %+v", outcome.PythonRuntimes)
		}
	})

	t.Run("markdown-it here-string stdin EOF produces exact 12 bytes HTML without fuel loop", func(t *testing.T) {
		var received atomic.Int64
		var captured bytes.Buffer
		fix := programtest.New(t, programtest.Options{
			Natives: func(string) map[string]command.NativeOperation {
				return map[string]command.NativeOperation{"wc": qualWCStage(&received, &captured)}
			},
		})
		fix.Runtime.PortablePython = runner

		raw, err := fix.Call(t, t.Context(), "markdown-it <<< 'abcd' | wc -c")
		testutil.FailErr(t, "markdown-it here-string pipeline", err)
		var outcome command.ProgramOutcome
		testutil.FailErr(t, "unmarshal outcome", json.Unmarshal([]byte(raw), &outcome))
		if outcome.Status != 0 || outcome.StopCode != "" {
			t.Fatalf("unexpected outcome: %+v", outcome)
		}
		if got := received.Load(); got != 12 {
			t.Fatalf("downstream wc received %d bytes (%q), want 12 bytes (<p>abcd</p>\\n)", got, captured.String())
		}
		if captured.String() != "<p>abcd</p>\n" {
			t.Fatalf("markdown-it HTML = %q, want %q", captured.String(), "<p>abcd</p>\n")
		}
		if len(outcome.PythonRuntimes) != 1 || outcome.PythonRuntimes[0].RuntimeKind != "bundled" || outcome.PythonRuntimes[0].Command != "markdown-it" {
			t.Fatalf("expected bundled markdown-it runtime fact on outcome, got %+v", outcome.PythonRuntimes)
		}
	})

	t.Run("markdown-it 80000-letter file delivers all 80008 bytes with budgeted preview", func(t *testing.T) {
		var received atomic.Int64
		fix := programtest.New(t, programtest.Options{
			Natives: func(string) map[string]command.NativeOperation {
				return map[string]command.NativeOperation{"wc": qualWCStage(&received, nil)}
			},
		})
		fix.Runtime.PortablePython = runner
		largeContent := strings.Repeat("a", 80000) + "\n"
		testutil.FailErr(t, "write large.md", os.WriteFile(filepath.Join(fix.Dir, "large.md"), []byte(largeContent), 0o600))

		raw, err := fix.Call(t, t.Context(), "markdown-it large.md | wc -c")
		testutil.FailErr(t, "markdown-it large.md pipeline", err)
		var outcome command.ProgramOutcome
		testutil.FailErr(t, "unmarshal outcome", json.Unmarshal([]byte(raw), &outcome))
		if outcome.Status != 0 || outcome.StopCode != "" {
			t.Fatalf("unexpected outcome: %+v", outcome)
		}
		if got := received.Load(); got != 80008 {
			t.Fatalf("downstream wc received %d bytes, want 80008", got)
		}
	})

	t.Run("markdown-it options and missing file error preserved", func(t *testing.T) {
		fix := programtest.New(t, programtest.Options{})
		fix.Runtime.PortablePython = runner

		raw, err := fix.Call(t, t.Context(), "markdown-it -v")
		testutil.FailErr(t, "markdown-it -v", err)
		var outV command.ProgramOutcome
		testutil.FailErr(t, "unmarshal -v outcome", json.Unmarshal([]byte(raw), &outV))
		if outV.Status != 0 || !strings.Contains(outV.Stdout, "markdown-it-py") {
			t.Fatalf("unexpected markdown-it -v outcome: %+v", outV)
		}

		rawMissing, err := fix.Call(t, t.Context(), "markdown-it missing.md")
		testutil.FailErr(t, "missing file should be ordinary exit 1", err)
		var outMissing command.ProgramOutcome
		testutil.FailErr(t, "unmarshal missing outcome", json.Unmarshal([]byte(rawMissing), &outMissing))
		if outMissing.Status != 1 || outMissing.StopCode != "" {
			t.Fatalf("expected ordinary exit 1 without host stop, got %+v", outMissing)
		}
	})

	t.Run("service guest vs command guest vs installed python3 parity", func(t *testing.T) {
		dir := t.TempDir()
		scratch := t.TempDir()
		testutil.FailErr(t, "write data.txt", os.WriteFile(filepath.Join(dir, "data.txt"), []byte("hello-world\n"), 0o600))
		scriptBody := "import os, sys\nprint(open('data.txt').read().strip(), sys.argv[1:], os.environ.get('PW_TAG', ''))\n"
		testutil.FailErr(t, "write helper.py", os.WriteFile(filepath.Join(dir, "helper.py"), []byte(scriptBody), 0o600))
		testutil.FailErr(t, "write scratch_helper.py", os.WriteFile(filepath.Join(scratch, "scratch_helper.py"), []byte("import sys; print('scratch:' + ','.join(sys.argv[1:]))\n"), 0o600))

		baseline, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
			Mode: pythonruntime.ModeScript, Script: "helper.py", Args: []string{"a", "--b"},
			CallID: "call-service", SessionID: "sess-parity", Actor: "fixture", InitiatingTool: "command",
			Roots: []pythondocuments.HostRootConfig{{ID: "root-1", Dir: dir, ReadOnly: true}}, ReadOnly: true,
		})
		testutil.FailErr(t, "run bundled service control", err)
		if !baseline.CleanCompletion || baseline.ExitCode != 0 {
			t.Fatalf("service control failed: %+v", baseline.Stop)
		}

		cmdTC, cmdOut := commandStreamsToolContext(dir, scratch, "fixture", "sess-parity", "call-command")
		var cmdCaptured bytes.Buffer
		cmdResp, err := runner.ExecuteCommand(t.Context(), command.PythonExecutionRequest{
			InitiatingTool:   "command",
			CommandName:      "python3",
			ProgramID:        "prog-parity",
			StageExecutionID: "stage-parity",
			Mode:             pythonruntime.ModeScript,
			Script:           filepath.Join(dir, "helper.py"),
			Args:             []string{"a", "--b"},
			RootPath:         dir,
			RootID:           "root-1",
			Stdin:            commandprogram.NullInput(),
			Stdout:           &cmdCaptured,
			Stderr:           io.Discard,
			ToolCtx:          cmdTC,
		})
		testutil.FailErr(t, "invoke command python3", err)
		if cmdResp.ExitCode != 0 || !cmdResp.StageStdoutDelivered {
			t.Fatalf("unexpected command python3 result: %+v", cmdResp)
		}
		if cmdCaptured.String() != baseline.Stdout {
			t.Fatalf("command guest stdout %q != service guest stdout %q", cmdCaptured.String(), baseline.Stdout)
		}
		if len(cmdOut.Facts.PythonStageRuntimes) != 1 {
			t.Fatalf("expected 1 PythonStageRuntimeFact, got %+v", cmdOut.Facts.PythonStageRuntimes)
		}
		rtFact := cmdOut.Facts.PythonStageRuntimes[0]
		if rtFact.RuntimeKind != "bundled" || rtFact.InitiatingTool != "command" || rtFact.Command != "python3" || rtFact.ExecutionID == "" || rtFact.ProgramID != "prog-parity" || rtFact.StageExecutionID != "stage-parity" {
			t.Fatalf("unexpected runtime fact: %+v", rtFact)
		}

		hostPy, lookErr := exec.LookPath("python3")
		if lookErr != nil {
			if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" {
				t.Fatalf("installed python3 not found on PATH during native qual: %v", lookErr)
			}
		} else {
			verOut, verErr := exec.CommandContext(t.Context(), hostPy, "--version").CombinedOutput()
			testutil.FailErr(t, "installed python3 --version", verErr)
			t.Logf("host python3 parity executed: path=%s version=%s", hostPy, strings.TrimSpace(string(verOut)))
			cmd := exec.CommandContext(t.Context(), hostPy, "helper.py", "a", "--b")
			cmd.Dir = dir
			hostOut, runErr := cmd.Output()
			testutil.FailErr(t, "installed python3 control", runErr)
			if string(hostOut) != cmdCaptured.String() {
				t.Fatalf("installed python3 stdout %q != command guest stdout %q", string(hostOut), cmdCaptured.String())
			}
		}

		var scratchOut bytes.Buffer
		_, err = runner.ExecuteCommand(t.Context(), command.PythonExecutionRequest{
			InitiatingTool:   "command",
			CommandName:      "python3",
			ProgramID:        "prog-parity",
			StageExecutionID: "stage-scratch",
			Mode:             pythonruntime.ModeScript,
			Script:           filepath.Join(scratch, "scratch_helper.py"),
			Args:             []string{"x", "y"},
			RootPath:         dir,
			RootID:           "root-1",
			Stdin:            commandprogram.NullInput(),
			Stdout:           &scratchOut,
			Stderr:           io.Discard,
			ToolCtx:          cmdTC,
		})
		testutil.FailErr(t, "invoke scratch script", err)
		if scratchOut.String() != "scratch:x,y\n" {
			t.Fatalf("scratch script stdout = %q, want %q", scratchOut.String(), "scratch:x,y\n")
		}
	})

	t.Run("bounded memory above inline limit, binary bytes, early pipe close, heredoc vs data pipe", func(t *testing.T) {
		dir := t.TempDir()
		scratch := t.TempDir()
		tc, _ := commandStreamsToolContext(dir, scratch, "fixture", "sess-streams", "call-streams")

		var largeBytes int64
		resLarge, err := runner.ExecuteCommand(t.Context(), command.PythonExecutionRequest{
			InitiatingTool:   "command",
			CommandName:      "python3",
			ProgramID:        "p1",
			StageExecutionID: "s-large",
			Mode:             pythonruntime.ModeCode,
			Code:             `import sys; [sys.stdout.buffer.write(b"x"*4096) for _ in range(100)]`,
			RootPath:         dir,
			RootID:           "root-1",
			Stdin:            commandprogram.NullInput(),
			Stdout:           qualByteCounterWriter{n: &largeBytes},
			Stderr:           io.Discard,
			ToolCtx:          tc,
		})
		testutil.FailErr(t, "invoke large producer", err)
		if resLarge.ExitCode != 0 || largeBytes != 409600 {
			t.Fatalf("large producer status=%d bytes=%d, want status=0 bytes=409600", resLarge.ExitCode, largeBytes)
		}

		var binBuf bytes.Buffer
		_, err = runner.ExecuteCommand(t.Context(), command.PythonExecutionRequest{
			InitiatingTool:   "command",
			CommandName:      "python3",
			ProgramID:        "p1",
			StageExecutionID: "s-bin",
			Mode:             pythonruntime.ModeCode,
			Code:             `import sys; sys.stdout.buffer.write(b"\x00\xff\xfe\xe2\x9c\x93\x00\x80")`,
			RootPath:         dir,
			RootID:           "root-1",
			Stdin:            commandprogram.NullInput(),
			Stdout:           &binBuf,
			Stderr:           io.Discard,
			ToolCtx:          tc,
		})
		testutil.FailErr(t, "invoke binary producer", err)
		wantBin := []byte{0x00, 0xff, 0xfe, 0xe2, 0x9c, 0x93, 0x00, 0x80}
		if !bytes.Equal(binBuf.Bytes(), wantBin) {
			t.Fatalf("binary stdout = %x, want %x", binBuf.Bytes(), wantBin)
		}

		pr, pw := io.Pipe()
		doneCh := make(chan command.PythonExecutionResponse, 1)
		go func() {
			defer pw.Close()
			respHead, _ := runner.ExecuteCommand(t.Context(), command.PythonExecutionRequest{
				InitiatingTool:   "command",
				CommandName:      "python3",
				ProgramID:        "p1",
				StageExecutionID: "s-head",
				Mode:             pythonruntime.ModeCode,
				Code:             `for i in range(5000): print(f"row-{i}", flush=True)`,
				RootPath:         dir,
				RootID:           "root-1",
				Stdin:            commandprogram.NullInput(),
				Stdout:           pw,
				Stderr:           io.Discard,
				ToolCtx:          tc,
			})
			doneCh <- respHead
		}()
		line, readErr := bufio.NewReader(pr).ReadString('\n')
		testutil.FailErr(t, "read first line", readErr)
		_ = pr.CloseWithError(commandprogram.ErrConsumerClosed)
		if line != "row-0\n" {
			t.Fatalf("first line = %q, want %q", line, "row-0\n")
		}
		if respHead := <-doneCh; !errors.Is(respHead.StageStdoutErr, commandprogram.ErrConsumerClosed) {
			t.Fatalf("expected ErrConsumerClosed on early close, got %+v", respHead.StageStdoutErr)
		}

		var heredocOut bytes.Buffer
		_, err = runner.ExecuteCommand(t.Context(), command.PythonExecutionRequest{
			InitiatingTool:   "command",
			CommandName:      "python3",
			ProgramID:        "p1",
			StageExecutionID: "s-heredoc",
			Mode:             pythonruntime.ModeStdin,
			RootPath:         dir,
			RootID:           "root-1",
			Stdin:            io.NopCloser(strings.NewReader("print('heredoc-ok')\n")),
			Stdout:           &heredocOut,
			Stderr:           io.Discard,
			ToolCtx:          tc,
		})
		testutil.FailErr(t, "invoke heredoc", err)
		if heredocOut.String() != "heredoc-ok\n" {
			t.Fatalf("heredoc stdout = %q, want %q", heredocOut.String(), "heredoc-ok\n")
		}

		var pipeOut bytes.Buffer
		_, err = runner.ExecuteCommand(t.Context(), command.PythonExecutionRequest{
			InitiatingTool:   "command",
			CommandName:      "python",
			ProgramID:        "p1",
			StageExecutionID: "s-pipe",
			Mode:             pythonruntime.ModeCode,
			Code:             `import sys; print(sys.stdin.read().upper())`,
			RootPath:         dir,
			RootID:           "root-1",
			Stdin:            io.NopCloser(strings.NewReader("abc")),
			Stdout:           &pipeOut,
			Stderr:           io.Discard,
			ToolCtx:          tc,
		})
		testutil.FailErr(t, "invoke data pipe -c", err)
		if pipeOut.String() != "ABC\n" {
			t.Fatalf("data pipe -c stdout = %q, want %q", pipeOut.String(), "ABC\n")
		}
	})

	t.Run("controlled HTTP server broken response preserves EffectUnknown and no replay", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Length", "1024")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		}))
		defer srv.Close()

		authority := pyhttpfixture.Authority(t, srv)
		httpRunner := toolhost.NewPortablePythonRunner(svc, boundary, new(toolexecution.Secrets), authority)

		dir := t.TempDir()
		tc, _ := commandStreamsToolContext(dir, t.TempDir(), toolprofiles.DefaultToolProfileID, "sess-http", "call-http")
		tc.Local.LoopbackConnectGranted = true
		tc.Local.LoopbackConnectPorts = authority.Tool.Local.LoopbackConnectPorts
		var outBuf, errBuf bytes.Buffer
		resp, err := httpRunner.ExecuteCommand(t.Context(), command.PythonExecutionRequest{
			CommandName:      "python3",
			ProgramID:        "prog-http",
			StageExecutionID: "stage-http",
			Mode:             pythonruntime.ModeCode,
			Code:             fmt.Sprintf("import requests\ntry:\n  r = requests.post(%q, data=b'x', timeout=5)\n  print('OK', r.status_code, len(r.content))\nexcept Exception as e:\n  print('EXC', type(e).__name__, e)\n", srv.URL),
			RootPath:         dir,
			RootID:           "root-1",
			Stdout:           &outBuf,
			Stderr:           &errBuf,
			ToolCtx:          tc,
		})
		testutil.FailErr(t, "ExecuteCommand with broken HTTP response", err)
		if got := hits.Load(); got != 1 {
			t.Fatalf("server hit count = %d, want 1 (must not replay); exit=%d stop=%v stdout=%q stderr=%q",
				got, resp.ExitCode, resp.StopReject, outBuf.String(), errBuf.String())
		}
		if resp.EffectCertainty != toolcontract.EffectUnknown {
			t.Fatalf("expected EffectUnknown after broken HTTP response, got %q (exit=%d stop=%v stdout=%q stderr=%q)",
				resp.EffectCertainty, resp.ExitCode, resp.StopReject, outBuf.String(), errBuf.String())
		}
		if resp.StopReject != nil && resp.StopReject.BeforeEffect {
			t.Fatal("expected BeforeEffect=false after HTTP request reached server")
		}
	})
}

func TestNativeQual_CommandPythonInterpreterFlags(t *testing.T) {
	svc := newNativeQualService(t, t.TempDir())
	boundary := newCommandStreamsBoundary(t)
	runner := toolhost.NewPortablePythonRunner(svc, boundary, new(toolexecution.Secrets), pythonhttp.HTTPAuthority{})

	t.Setenv("VIRTUAL_ENV", "")

	cases := []struct {
		name       string
		command    string
		wantStdout string
	}{
		{
			name:       "default optimize 0 and debug true",
			command:    `python3 -c "import sys; print(sys.flags.optimize, __debug__)"`,
			wantStdout: "0 True\n",
		},
		{
			name:       "-O sets optimize 1 and debug false",
			command:    `python3 -O -c "import sys; print(sys.flags.optimize, __debug__)"`,
			wantStdout: "1 False\n",
		},
		{
			name:       "-OO sets optimize 2 and strips docstrings",
			command:    "python3 -OO -c 'import sys\ndef f():\n    \"doc\"\nprint(sys.flags.optimize, __debug__, f.__doc__)'",
			wantStdout: "2 False None\n",
		},
		{
			name:       "combined -uO sets optimize 1 and debug false",
			command:    `python3 -uO -c "import sys; print(sys.flags.optimize, __debug__)"`,
			wantStdout: "1 False\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fix := programtest.New(t, programtest.Options{})
			fix.Runtime.PortablePython = runner
			raw, err := fix.Call(t, t.Context(), tc.command)
			testutil.FailErr(t, "run "+tc.name, err)
			var outcome command.ProgramOutcome
			testutil.FailErr(t, "unmarshal outcome", json.Unmarshal([]byte(raw), &outcome))
			if outcome.Status != 0 || outcome.StopCode != "" {
				t.Fatalf("unexpected outcome: %+v refusal=%+v", outcome, outcome.Refusal)
			}
			if outcome.Stdout != tc.wantStdout {
				t.Fatalf("stdout = %q, want %q", outcome.Stdout, tc.wantStdout)
			}
			if len(outcome.PythonRuntimes) != 1 || outcome.PythonRuntimes[0].RuntimeKind != "bundled" {
				t.Fatalf("expected bundled runtime fact, got %+v", outcome.PythonRuntimes)
			}
		})
	}

	t.Run("extensionless session-scratch script preserves flag-shaped program args", func(t *testing.T) {
		fix := programtest.New(t, programtest.Options{})
		fix.Runtime.PortablePython = runner
		scratchDir := t.TempDir()
		scriptPath := filepath.Join(scratchDir, "mytool")
		scriptBody := "import sys\nprint(sys.flags.optimize, __debug__, '|'.join(sys.argv[1:]))\n"
		testutil.FailErr(t, "write extensionless scratch script", os.WriteFile(scriptPath, []byte(scriptBody), 0o600))
		fix.Configure = func(tc *tools.ToolContext) {
			tc.Host.SessionScratchDir = scratchDir
		}

		raw, err := fix.Call(t, t.Context(), fmt.Sprintf("python3 -O %q -O --version -c foo", scriptPath))
		testutil.FailErr(t, "run extensionless scratch script", err)
		var outcome command.ProgramOutcome
		testutil.FailErr(t, "unmarshal outcome", json.Unmarshal([]byte(raw), &outcome))
		if outcome.Status != 0 || outcome.StopCode != "" {
			t.Fatalf("unexpected outcome: %+v", outcome)
		}
		want := "1 False -O|--version|-c|foo\n"
		if outcome.Stdout != want {
			t.Fatalf("stdout = %q, want %q", outcome.Stdout, want)
		}
		if len(outcome.PythonRuntimes) != 1 || outcome.PythonRuntimes[0].RuntimeKind != "bundled" {
			t.Fatalf("expected bundled runtime fact, got %+v", outcome.PythonRuntimes)
		}
	})
}

func TestNativeQual_CommandBundledHelpPipAndHTTPServerLifecycle(t *testing.T) {
	svc := newNativeQualService(t, t.TempDir())
	boundary := newCommandStreamsBoundary(t)
	runner := toolhost.NewPortablePythonRunner(svc, boundary, new(toolexecution.Secrets), pythonhttp.HTTPAuthority{})
	hostRT, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		ConfigRoot: configlayout.FindModuleRoot(),
		Catalog:    extpackstest.StockCatalog(t),
	})
	testutil.FailErr(t, "build production toolhost runtime", err)
	hostRT.Commands.SetPortablePython(svc)
	cmdServices := hostRT.Commands
	t.Setenv("VIRTUAL_ENV", "")

	callBundled := func(t *testing.T, fix *programtest.Fixture, cmd string) command.ProgramOutcome {
		t.Helper()
		svc.SetReceiptStore(pythonevidence.NewSQLReceiptStore(fix.Database))
		raw, err := fix.Invoke(t, t.Context(), "command", map[string]any{
			"command":        cmd,
			"python_runtime": "bundled",
		}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			return fix.Runtime.Run(ctx, "command", args, tc)
		})
		testutil.FailErr(t, "run bundled command "+cmd, err)
		var outcome command.ProgramOutcome
		testutil.FailErr(t, "unmarshal outcome", json.Unmarshal([]byte(raw), &outcome))
		return outcome
	}

	t.Run("targeted portablepython.help through explicit bundled command stage", func(t *testing.T) {
		fix := programtest.New(t, programtest.Options{})
		fix.Runtime.PortablePython = runner
		outcome := callBundled(t, fix, "python3 -m portablepython.help markdown_it")
		if outcome.Status != 0 || outcome.StopCode != "" || !strings.Contains(outcome.Stdout, "markdown_it") {
			t.Fatalf("unexpected targeted portablepython.help outcome: status=%d stop=%q stdout=%q", outcome.Status, outcome.StopCode, outcome.Stdout)
		}
		if len(outcome.PythonRuntimes) != 1 || outcome.PythonRuntimes[0].RuntimeKind != "bundled" || outcome.PythonRuntimes[0].ExecutionID == "" {
			t.Fatalf("expected linked bundled execution fact, got %+v", outcome.PythonRuntimes)
		}
		var persistedEvidenceRef string
		testutil.FailErr(t, "query persisted help execution receipt", fix.Database.QueryRowContext(
			t.Context(),
			`SELECT evidence_ref FROM invocation_program_executions WHERE id = ? AND program_id = ?`,
			outcome.PythonRuntimes[0].StageExecutionID,
			outcome.ProgramID,
		).Scan(&persistedEvidenceRef))
		if persistedEvidenceRef != outcome.PythonRuntimes[0].ExecutionID {
			t.Fatalf("persisted evidence link mismatch: db=%q outcome=%q",
				persistedEvidenceRef, outcome.PythonRuntimes[0].ExecutionID)
		}
	})

	t.Run("read-only pip list under read-only authority through explicit bundled command stage", func(t *testing.T) {
		fix := programtest.New(t, programtest.Options{})
		fix.Runtime.PortablePython = runner
		fix.Configure = func(tc *tools.ToolContext) {
			tc.Source.ReadOnly = true
			tc.Source.AskMode = true
		}
		outcome := callBundled(t, fix, "python3 -m pip list")
		if outcome.Status != 0 || outcome.StopCode != "" || !strings.Contains(strings.ToLower(outcome.Stdout), "pytest") {
			t.Fatalf("unexpected read-only pip list outcome: status=%d stop=%q stdout=%q", outcome.Status, outcome.StopCode, outcome.Stdout)
		}
		if len(outcome.PythonRuntimes) != 1 || outcome.PythonRuntimes[0].RuntimeKind != "bundled" || outcome.PythonRuntimes[0].ExecutionID == "" {
			t.Fatalf("expected linked bundled execution fact for pip list, got %+v", outcome.PythonRuntimes)
		}
		var persistedPipEvidenceRef string
		testutil.FailErr(t, "query persisted pip list execution evidence", fix.Database.QueryRowContext(
			t.Context(),
			`SELECT evidence_ref FROM invocation_program_executions WHERE id = ? AND program_id = ?`,
			outcome.PythonRuntimes[0].StageExecutionID,
			outcome.ProgramID,
		).Scan(&persistedPipEvidenceRef))
		if persistedPipEvidenceRef != outcome.PythonRuntimes[0].ExecutionID {
			t.Fatalf("persisted pip evidence link mismatch: db=%q outcome=%q",
				persistedPipEvidenceRef, outcome.PythonRuntimes[0].ExecutionID)
		}
	})

	t.Run("managed http.server preview handle lifecycle through explicit bundled command stage", func(t *testing.T) {
		fix := programtest.New(t, programtest.Options{})
		fix.Runtime.PortablePython = runner
		testutil.FailErr(t, "write preview index.html", os.WriteFile(filepath.Join(fix.Dir, "index.html"), []byte("hello-preview\n"), 0o600))

		outcome := callBundled(t, fix, "python3 -m http.server 0")
		if outcome.Status != 0 || outcome.StopCode != "" {
			t.Fatalf("unexpected http.server outcome: %+v refusal=%+v", outcome, outcome.Refusal)
		}
		if len(outcome.PythonRuntimes) != 1 || outcome.PythonRuntimes[0].RuntimeKind != "bundled" || outcome.PythonRuntimes[0].ExecutionID == "" || outcome.PythonRuntimes[0].ReceiptID == "" {
			t.Fatalf("expected linked bundled guest receipt for http.server, got %+v", outcome.PythonRuntimes)
		}

		// Verify persisted receipt link for the exact producing stage in invocation_program_executions.
		var persistedOwnerRef, persistedEvidenceRef string
		testutil.FailErr(t, "query persisted http.server receipt", fix.Database.QueryRowContext(
			t.Context(),
			`SELECT owner_ref, evidence_ref FROM invocation_program_executions WHERE id = ? AND program_id = ?`,
			outcome.PythonRuntimes[0].StageExecutionID,
			outcome.ProgramID,
		).Scan(&persistedOwnerRef, &persistedEvidenceRef))
		if persistedOwnerRef != outcome.PythonRuntimes[0].ReceiptID || persistedEvidenceRef != outcome.PythonRuntimes[0].ExecutionID {
			t.Fatalf("persisted http.server receipt link mismatch: db=(%q,%q) outcome=(%q,%q)",
				persistedOwnerRef, persistedEvidenceRef, outcome.PythonRuntimes[0].ReceiptID, outcome.PythonRuntimes[0].ExecutionID)
		}

		// Verify handle identity and active listing through the CommandServices product boundary.
		active := cmdServices.ActivePythonPreviewJobs()
		if len(active) != 1 || active[0].JobID == "" || !active[0].Active || active[0].Address == "" || active[0].ExecutionID != outcome.PythonRuntimes[0].ExecutionID {
			t.Fatalf("expected 1 active preview job matching execution %q, got %+v", outcome.PythonRuntimes[0].ExecutionID, active)
		}
		jobID := active[0].JobID
		previewURL := "http://" + active[0].Address

		// Bounded loopback GET serves the workspace file.
		client := &http.Client{Timeout: 2 * time.Second}
		resp, err := client.Get(previewURL + "/index.html")
		testutil.FailErr(t, "GET managed http.server preview", err)
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		testutil.FailErr(t, "read preview response", readErr)
		if resp.StatusCode != http.StatusOK || string(body) != "hello-preview\n" {
			t.Fatalf("preview GET = %d %q, want 200 %q", resp.StatusCode, string(body), "hello-preview\n")
		}

		// Stop via CommandServices product job boundary, verify removal from active jobs and listener shutdown.
		stopCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		testutil.FailErr(t, "StopPythonPreviewJob", cmdServices.StopPythonPreviewJob(stopCtx, jobID))
		if remaining := cmdServices.ActivePythonPreviewJobs(); len(remaining) != 0 {
			t.Fatalf("preview job still listed active after StopPythonPreviewJob: %+v", remaining)
		}
		if afterResp, afterErr := client.Get(previewURL + "/index.html"); afterErr == nil {
			_ = afterResp.Body.Close()
			t.Fatalf("expected listener shutdown (connection error) after StopPreviewJob, got status %d", afterResp.StatusCode)
		}
	})
}
