package command_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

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

// wcByteCounter is a minimal native wc -c stage that records the exact byte
// count delivered to the downstream consumer and exits 0.
func wcByteCounter(received *atomic.Int64) command.NativeOperation {
	return command.NativeOperation{
		Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
			return command.NativePrepared{
				Mode:   "default",
				Review: commandprogram.BoundArgv{Command: "wc"}.Review("wc"),
				Invoke: func(_ context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
					n, err := io.Copy(io.Discard, streams.Input)
					if err != nil {
						return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.NoEffect}, err
					}
					received.Store(n)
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

			_, err := fix.Call(t, t.Context(), tc.source)
			if err == nil {
				t.Fatalf("%s unexpectedly succeeded on truncated stdout", tc.source)
			}
			var incomplete *command.PythonIncompleteStreamError
			if !errors.As(err, &incomplete) {
				t.Fatalf("expected *command.PythonIncompleteStreamError, got %T: %v", err, err)
			}
			if !incomplete.StdoutTruncated || incomplete.StderrTruncated {
				t.Fatalf("unexpected truncation flags: %+v", incomplete)
			}
			if incomplete.ReceiptID != "py-rcpt-1" || incomplete.ExecutionID != "py-exec-1" {
				t.Fatalf("receipt/execution identity not preserved: %+v", incomplete)
			}
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != string(pythonruntime.StopOutputLimitExceeded) {
				t.Fatalf("expected rejection code %s, got %+v", pythonruntime.StopOutputLimitExceeded, reject)
			}
			if got := consumerBytes.Load(); got != 0 {
				t.Fatalf("downstream consumer received %d bytes, want 0 (must never deliver 65536 truncated bytes)", got)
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

		_, err := fix.Call(t, t.Context(), "markdown-it large.md > out.html")
		if err == nil {
			t.Fatal("redirect unexpectedly succeeded on truncated stdout")
		}
		var incomplete *command.PythonIncompleteStreamError
		if !errors.As(err, &incomplete) || !incomplete.StdoutTruncated {
			t.Fatalf("expected stdout incomplete stream error, got %v", err)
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

		_, err := fix.Call(t, t.Context(), `x=$(markdown-it large.md); echo "$x"`)
		if err == nil {
			t.Fatal("command substitution unexpectedly succeeded on truncated stdout")
		}
		var incomplete *command.PythonIncompleteStreamError
		if !errors.As(err, &incomplete) || !incomplete.StdoutTruncated {
			t.Fatalf("expected stdout incomplete stream error, got %v", err)
		}
	})

	t.Run("stderr truncation blocks 2>&1 pipeline and 2> redirect", func(t *testing.T) {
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

		_, err := fix.Call(t, t.Context(), "markdown-it large.md 2>&1 | wc -c")
		if err == nil {
			t.Fatal("2>&1 pipeline unexpectedly succeeded on truncated stderr")
		}
		var incomplete *command.PythonIncompleteStreamError
		if !errors.As(err, &incomplete) || !incomplete.StderrTruncated {
			t.Fatalf("expected stderr incomplete stream error, got %v", err)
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

		out, err := fix.Call(t, t.Context(), "markdown-it large.md")
		testutil.FailErr(t, "top-level truncated preview should succeed", err)
		if !strings.Contains(out, preview) {
			t.Fatalf("expected shortened preview in model output, got %q", out)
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

		_, err := fix.Call(t, t.Context(), "markdown-it small.md | wc -c")
		testutil.FailErr(t, "model-only stderr truncation should not block clean stdout pipe", err)
		if got := consumerBytes.Load(); got != 12 {
			t.Fatalf("downstream consumer received %d bytes, want 12", got)
		}
	})
}

func TestPythonIncompleteStreamGuardPreservesGuestStopEffectsAndReceipt(t *testing.T) {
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
				HasEffects:      true,
				StopCode:        string(pythonruntime.StopWorkLimitExceeded),
				StopMsg:         "guest work limit exceeded",
			}, nil
		},
	}

	_, err := fix.Call(t, t.Context(), "markdown-it large.md | wc -c")
	if err == nil {
		t.Fatal("expected guest stop error")
	}
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != string(pythonruntime.StopWorkLimitExceeded) {
		t.Fatalf("expected preserved guest stop %s, got %+v (err=%v)", pythonruntime.StopWorkLimitExceeded, reject, err)
	}
	if reject.Data["receipt_id"] != "py-rcpt-stop" || reject.Data["execution_id"] != "py-exec-stop" {
		t.Fatalf("expected receipt/execution IDs preserved in rejection facts, got %+v", reject.Data)
	}
	if got := consumerBytes.Load(); got != 0 {
		t.Fatalf("downstream consumer received %d bytes on stopped truncated run, want 0", got)
	}
}
