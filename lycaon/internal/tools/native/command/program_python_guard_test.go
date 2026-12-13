package command_test

import (
	"context"
	"database/sql"
	"encoding/json"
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
			if last.State != "completed" || last.StatusCode != 0 || last.StopCode != "" {
				t.Fatalf("expected successful last stage wc, got %+v", last)
			}
			pipe := stages["|"]
			if pipe.StatusCode != 1 || pipe.StopCode != string(pythonruntime.StopOutputLimitExceeded) || pipe.Complete || pipe.PublicationEligible {
				t.Fatalf("unexpected aggregate pipeline receipt: %+v", pipe)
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
			pipe := stages["|"]
			if pipe.State != "completed" || pipe.StatusCode != 3 || pipe.StopCode != "" || pipe.PublicationEligible {
				t.Fatalf("expected aggregate pipeline status 3 without host stop, got %+v", pipe)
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
						BeforeEffect:    tc.beforeEffect,
						StopCode:        string(pythonruntime.StopWorkLimitExceeded),
						StopMsg:         "guest work limit exceeded",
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
