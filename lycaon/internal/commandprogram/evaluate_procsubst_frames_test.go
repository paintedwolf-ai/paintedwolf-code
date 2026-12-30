package commandprogram

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func openFirstWriteProcSubst(req OperationRequest) (io.WriteCloser, error) {
	if len(req.Argv) < 2 {
		return nil, errors.New("missing process substitution argument")
	}
	sub := req.Argv[1].ProcessSubstitution()
	if sub == nil {
		return nil, errors.New("argument is not a process substitution")
	}
	wc, ok := sub.OpenWriter()
	if !ok {
		return nil, errors.New("process substitution writer unavailable")
	}
	return wc, nil
}

func isolatedFrameHandlers(clock Clock, holding, passStarted, outerClosed chan struct{}, onReaderClosed func()) map[string]func(context.Context, OperationRequest, Streams) (toolcontract.ProducerResult, error) {
	var holdOnce sync.Once
	var passOnce sync.Once
	holdFn := func(ctx context.Context, _ OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
		holdOnce.Do(func() { close(holding) })
		<-ctx.Done()
		return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
	}
	return map[string]func(context.Context, OperationRequest, Streams) (toolcontract.ProducerResult, error){
		"readfirst": func(_ context.Context, req OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
			rc, err := openFirstProcSubst(req)
			if err != nil {
				return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
			}
			buf := make([]byte, 2)
			_, _ = io.ReadFull(rc, buf)
			<-holding
			if passStarted != nil {
				<-passStarted
			}
			_ = rc.Close()
			if onReaderClosed != nil {
				onReaderClosed()
			}
			close(outerClosed)
			return completedOutcome(0), nil
		},
		"relay": func(_ context.Context, req OperationRequest, streams Streams) (toolcontract.ProducerResult, error) {
			rc, err := openFirstProcSubst(req)
			if err != nil {
				return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
			}
			defer func() { _ = rc.Close() }()
			buf := make([]byte, 2)
			_, _ = io.ReadFull(rc, buf)
			_, _ = streams.Output.Write(buf)
			<-outerClosed
			if _, err := io.WriteString(streams.Output, "more\n"); err != nil {
				return toolcontract.ProducerResult{Status: 141, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, err
			}
			return completedOutcome(0), nil
		},
		"hold": holdFn,
		"timeout": func(ctx context.Context, req OperationRequest, streams Streams) (toolcontract.ProducerResult, error) {
			return RunTimeout(ctx, clock, TimeoutPlan{Duration: time.Minute}, nil, func(inner context.Context, _ *SignalRelay) (toolcontract.ProducerResult, error) {
				return holdFn(inner, req, streams)
			})
		},
		"pass": func(ctx context.Context, _ OperationRequest, streams Streams) (toolcontract.ProducerResult, error) {
			if passStarted != nil {
				passOnce.Do(func() { close(passStarted) })
			}
			buf := make([]byte, 64)
			for {
				if ctx.Err() != nil {
					return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
				}
				n, err := streams.Input.Read(buf)
				if n > 0 {
					if _, werr := streams.Output.Write(buf[:n]); werr != nil {
						return toolcontract.ProducerResult{Status: 141, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, testExecutorClosure{err: werr}
					}
				}
				if err != nil {
					if errors.Is(err, io.EOF) {
						return completedOutcome(0), nil
					}
					return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, err
				}
			}
		},
	}
}

func TestProcessSubstitutionIsolatedFramesCancelCause(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		source   string
		waitPass bool
		want     []string
	}{
		{
			name:   "direct",
			source: "readfirst <(relay <(echo a; hold; echo inner_after); echo outer_after); echo after",
			want:   []string{"echo inner_after", "echo outer_after", "echo after"},
		},
		{
			name:   "subshell",
			source: "readfirst <(relay <(echo a; (hold); echo inner_after); echo outer_after); echo after",
			want:   []string{"echo inner_after", "echo outer_after", "echo after"},
		},
		{
			name:   "command_substitution",
			source: "readfirst <(relay <(echo a; x=$(hold); echo inner_after); echo outer_after); echo after",
			want:   []string{"echo inner_after", "echo outer_after", "echo after"},
		},
		{
			name:     "pipe_first",
			source:   "readfirst <(relay <(echo a; hold | pass; echo inner_after); echo outer_after); echo after",
			waitPass: true,
			want:     []string{"echo inner_after", "echo outer_after", "echo after"},
		},
		{
			name:     "pipe_last",
			source:   "readfirst <(relay <(echo a; pass | hold; echo inner_after); echo outer_after); echo after",
			waitPass: true,
			want:     []string{"echo inner_after", "echo outer_after", "echo after"},
		},
		{
			name:   "function",
			source: "fn() { hold; }; readfirst <(relay <(echo a; fn; echo inner_after); echo outer_after); echo after",
			want:   []string{"echo inner_after", "echo outer_after", "echo after"},
		},
		{
			name:   "loop",
			source: "readfirst <(relay <(echo a; for i in 1; do hold; done; echo inner_after); echo outer_after); echo after",
			want:   []string{"echo inner_after", "echo outer_after", "echo after"},
		},
		{
			name:   "timeout",
			source: "readfirst <(relay <(echo a; timeout 60 hold; echo inner_after); echo outer_after); echo after",
			want:   []string{"echo inner_after", "echo outer_after", "echo after"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/reader_closes", func(t *testing.T) {
			t.Parallel()
			f := newEvalFixture(t)
			holding := make(chan struct{})
			var passStarted chan struct{}
			if tc.waitPass {
				passStarted = make(chan struct{})
			}
			outerClosed := make(chan struct{})
			f.ports.Dispatch = &procSubstTestDispatch{
				Dispatch: f.ports.Dispatch,
				handlers: isolatedFrameHandlers(SystemClock(), holding, passStarted, outerClosed, nil),
			}
			out, err := f.run(t, t.Context(), tc.source)
			if err != nil || out.Stop != nil {
				t.Fatalf("unexpected stop on reader close (%s): outcome=%+v err=%v", tc.name, out, err)
			}
			if !strings.Contains(f.stdout.String(), "after\n") {
				t.Fatalf("stdout = %q, want after to run", f.stdout.String())
			}
			if got := out.Starts.Unstarted(); len(got) != 0 {
				t.Fatalf("unstarted = %q, want empty", unstartedTexts(t, tc.source, got))
			}
		})

		t.Run(tc.name+"/program_stops", func(t *testing.T) {
			t.Parallel()
			f := newEvalFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			holding := make(chan struct{})
			var passStarted chan struct{}
			if tc.waitPass {
				passStarted = make(chan struct{})
			}
			outerClosed := make(chan struct{})
			f.ports.Dispatch = &procSubstTestDispatch{
				Dispatch: f.ports.Dispatch,
				handlers: isolatedFrameHandlers(SystemClock(), holding, passStarted, outerClosed, cancel),
			}
			out, err := f.run(t, ctx, tc.source)
			if err == nil && out.Stop == nil {
				t.Fatalf("expected stop on program stop (%s), got outcome=%+v", tc.name, out)
			}
			if out.Stop == nil || out.Stop.Kind != StopInterrupted {
				t.Fatalf("stop = %+v, want %s", out.Stop, StopInterrupted)
			}
			got := unstartedTexts(t, tc.source, out.Starts.Unstarted())
			if !slices.Equal(got, tc.want) {
				t.Fatalf("unstarted = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProcessSubstitutionOutputStreamCancelCause(t *testing.T) {
	t.Parallel()

	t.Run("output_stream_in_main_program_is_not_contained", func(t *testing.T) {
		t.Parallel()
		rootLatch := &OutcomeLatch{}
		_ = rootLatch.RecordWithCause("exec-root", toolcontract.ProducerResult{
			Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone,
		}, true, InterruptConsumerClosed)
		if rootLatch.Contained() {
			t.Fatal("root OutcomeLatch without parent must never report Contained")
		}
		if stop, ok := rootLatch.Stop(); !ok || stop.Cause != InterruptProgramStopped {
			t.Fatalf("root latch stop = (%+v, %t), want Cause=%v", stop, ok, InterruptProgramStopped)
		}

		f := newEvalFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		holding := make(chan struct{})
		handlers := map[string]func(context.Context, OperationRequest, Streams) (toolcontract.ProducerResult, error){
			"failwrite": func(_ context.Context, req OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
				wc, err := openFirstWriteProcSubst(req)
				if err != nil {
					return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
				}
				<-holding
				cancel()
				_ = wc.Close()
				return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, context.Canceled
			},
			"hold": func(ctx context.Context, _ OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
				close(holding)
				<-ctx.Done()
				return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
			},
		}
		f.ports.Dispatch = &procSubstTestDispatch{Dispatch: f.ports.Dispatch, handlers: handlers}

		source := "failwrite >(hold); echo after"
		out, err := f.run(t, ctx, source)
		if err == nil && out.Stop == nil {
			t.Fatalf("expected main-program >(…) interruption to stop program, got outcome=%+v", out)
		}
		if out.Stop == nil || out.Stop.Kind != StopInterrupted || out.Stop.Cause != InterruptProgramStopped {
			t.Fatalf("stop = %+v, want interrupted/program_stopped", out.Stop)
		}
		if strings.Contains(f.stdout.String(), "after") {
			t.Fatalf("stdout = %q, echo after must not run", f.stdout.String())
		}
		got := unstartedTexts(t, source, out.Starts.Unstarted())
		if !slices.Equal(got, []string{"echo after"}) {
			t.Fatalf("unstarted = %q, want [echo after]", got)
		}
	})

	t.Run("output_stream_inside_input_stream_reader_closes", func(t *testing.T) {
		t.Parallel()
		f := newEvalFixture(t)
		holding := make(chan struct{})
		outerClosed := make(chan struct{})
		handlers := map[string]func(context.Context, OperationRequest, Streams) (toolcontract.ProducerResult, error){
			"readfirst": func(_ context.Context, req OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
				rc, err := openFirstProcSubst(req)
				if err != nil {
					return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
				}
				buf := make([]byte, 2)
				_, _ = io.ReadFull(rc, buf)
				<-holding
				_ = rc.Close()
				close(outerClosed)
				return completedOutcome(0), nil
			},
			"feed": func(_ context.Context, req OperationRequest, streams Streams) (toolcontract.ProducerResult, error) {
				wc, err := openFirstWriteProcSubst(req)
				if err != nil {
					return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
				}
				defer func() { _ = wc.Close() }()
				<-outerClosed
				if _, err := io.WriteString(streams.Output, "more\n"); err != nil {
					return toolcontract.ProducerResult{Status: 141, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, err
				}
				return completedOutcome(0), nil
			},
			"hold": func(ctx context.Context, _ OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
				close(holding)
				<-ctx.Done()
				return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
			},
		}
		f.ports.Dispatch = &procSubstTestDispatch{Dispatch: f.ports.Dispatch, handlers: handlers}

		source := "readfirst <(echo a; feed >(hold); echo inner_after); echo after"
		out, err := f.run(t, t.Context(), source)
		if err != nil || out.Stop != nil {
			t.Fatalf("unexpected stop for >(…) inside <(…) on reader close: outcome=%+v err=%v", out, err)
		}
		if !strings.Contains(f.stdout.String(), "after\n") {
			t.Fatalf("stdout = %q, want after to run", f.stdout.String())
		}
		if got := out.Starts.Unstarted(); len(got) != 0 {
			t.Fatalf("unstarted = %q, want empty", unstartedTexts(t, source, got))
		}
	})

	t.Run("output_stream_inside_input_stream_program_stops", func(t *testing.T) {
		t.Parallel()
		f := newEvalFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		holding := make(chan struct{})
		outerClosed := make(chan struct{})
		handlers := map[string]func(context.Context, OperationRequest, Streams) (toolcontract.ProducerResult, error){
			"readfirst": func(_ context.Context, req OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
				rc, err := openFirstProcSubst(req)
				if err != nil {
					return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
				}
				buf := make([]byte, 2)
				_, _ = io.ReadFull(rc, buf)
				<-holding
				cancel()
				_ = rc.Close()
				close(outerClosed)
				return completedOutcome(0), nil
			},
			"feed": func(_ context.Context, req OperationRequest, streams Streams) (toolcontract.ProducerResult, error) {
				wc, err := openFirstWriteProcSubst(req)
				if err != nil {
					return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
				}
				defer func() { _ = wc.Close() }()
				<-outerClosed
				if _, err := io.WriteString(streams.Output, "more\n"); err != nil {
					return toolcontract.ProducerResult{Status: 141, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, err
				}
				return completedOutcome(0), nil
			},
			"hold": func(ctx context.Context, _ OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
				close(holding)
				<-ctx.Done()
				return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
			},
		}
		f.ports.Dispatch = &procSubstTestDispatch{Dispatch: f.ports.Dispatch, handlers: handlers}

		source := "readfirst <(echo a; feed >(hold); echo inner_after); echo after"
		out, err := f.run(t, ctx, source)
		if err == nil && out.Stop == nil {
			t.Fatalf("expected stop for >(…) inside <(…) on program stop, got outcome=%+v", out)
		}
		if out.Stop == nil || out.Stop.Kind != StopInterrupted {
			t.Fatalf("stop = %+v, want %s", out.Stop, StopInterrupted)
		}
		got := unstartedTexts(t, source, out.Starts.Unstarted())
		if !slices.Equal(got, []string{"echo inner_after", "echo after"}) {
			t.Fatalf("unstarted = %q, want [echo inner_after echo after]", got)
		}
	})
}

func TestClosedStreamPipelineSettlement(t *testing.T) {
	t.Parallel()

	stageBModes := []struct {
		name string
	}{
		{name: "complete"},
		{name: "fail"},
		{name: "interrupted"},
		{name: "refused"},
	}
	readerModes := []struct {
		name       string
		closeEarly bool
	}{
		{name: "reader_closes_early", closeEarly: true},
		{name: "reader_reads_to_end", closeEarly: false},
	}
	depths := []struct {
		name   string
		source string
	}{
		{name: "one_level", source: "reader <(echo a; stageA | stageB); echo after"},
		{name: "two_levels", source: "reader <(relay <(echo a; stageA | stageB)); echo after"},
	}

	for _, depth := range depths {
		for _, readerMode := range readerModes {
			for _, bMode := range stageBModes {
				wantAfter := true
				if bMode.name == "refused" {
					wantAfter = false
				} else if !readerMode.closeEarly && bMode.name == "interrupted" {
					wantAfter = false
				}

				name := depth.name + "/" + readerMode.name + "/b_" + bMode.name
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					f := newEvalFixture(t)
					aStarted := make(chan struct{})
					bStarted := make(chan struct{})
					outerClosed := make(chan struct{})
					var aOnce, bOnce sync.Once

					handlers := map[string]func(context.Context, OperationRequest, Streams) (toolcontract.ProducerResult, error){
						"reader": func(_ context.Context, req OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
							rc, err := openFirstProcSubst(req)
							if err != nil {
								return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
							}
							if readerMode.closeEarly {
								buf := make([]byte, 2)
								_, _ = io.ReadFull(rc, buf)
								<-aStarted
								<-bStarted
								_ = rc.Close()
								close(outerClosed)
								return completedOutcome(0), nil
							}
							_, _ = io.Copy(io.Discard, rc)
							_ = rc.Close()
							return completedOutcome(0), nil
						},
						"relay": func(_ context.Context, req OperationRequest, streams Streams) (toolcontract.ProducerResult, error) {
							rc, err := openFirstProcSubst(req)
							if err != nil {
								return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
							}
							defer func() { _ = rc.Close() }()
							if readerMode.closeEarly {
								buf := make([]byte, 2)
								_, _ = io.ReadFull(rc, buf)
								_, _ = streams.Output.Write(buf)
								<-outerClosed
								if _, err := io.WriteString(streams.Output, "more\n"); err != nil {
									return toolcontract.ProducerResult{Status: 141, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, err
								}
								return completedOutcome(0), nil
							}
							_, _ = io.Copy(streams.Output, rc)
							return completedOutcome(0), nil
						},
						"stageA": func(ctx context.Context, _ OperationRequest, streams Streams) (toolcontract.ProducerResult, error) {
							aOnce.Do(func() { close(aStarted) })
							if readerMode.closeEarly {
								if depth.name == "one_level" {
									<-outerClosed
									return toolcontract.ProducerResult{Status: 141, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, testExecutorClosure{err: ErrConsumerClosed}
								}
								<-ctx.Done()
								return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
							}
							_, _ = io.WriteString(streams.Output, "payload\n")
							return completedOutcome(0), nil
						},
						"stageB": func(ctx context.Context, _ OperationRequest, streams Streams) (toolcontract.ProducerResult, error) {
							bOnce.Do(func() { close(bStarted) })
							switch bMode.name {
							case "complete":
								_, _ = io.Copy(io.Discard, streams.Input)
								return completedOutcome(0), nil
							case "fail":
								_, _ = io.Copy(io.Discard, streams.Input)
								return completedOutcome(1), nil
							case "interrupted":
								if readerMode.closeEarly {
									if depth.name == "one_level" {
										<-outerClosed
										_, _ = io.Copy(io.Discard, streams.Input)
										return toolcontract.ProducerResult{Status: 141, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, testExecutorClosure{err: ErrConsumerClosed}
									}
									<-ctx.Done()
									return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
								}
								return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, context.Canceled
							case "refused":
								if readerMode.closeEarly {
									if depth.name == "one_level" {
										<-outerClosed
									} else {
										<-ctx.Done()
									}
									_, _ = io.Copy(io.Discard, streams.Input)
								}
								return toolcontract.ProducerResult{
									Status:          1,
									Terminal:        toolcontract.ProducerRefused,
									StopCode:        policycode.SurveyPathEscape,
									EffectCertainty: toolcontract.EffectNone,
								}, nil
							default:
								t.Fatalf("unknown stageB mode %q", bMode.name)
								return completedOutcome(0), nil
							}
						},
					}
					f.ports.Dispatch = &procSubstTestDispatch{Dispatch: f.ports.Dispatch, handlers: handlers}

					out, err := f.run(t, t.Context(), depth.source)
					gotAfter := strings.Contains(f.stdout.String(), "after\n")
					if gotAfter != wantAfter {
						t.Fatalf("after ran = %t, want %t (stdout=%q outcome=%+v err=%v)", gotAfter, wantAfter, f.stdout.String(), out, err)
					}
					if wantAfter && (err != nil || out.Stop != nil) {
						t.Fatalf("unexpected stop: outcome=%+v err=%v", out, err)
					}
					if !wantAfter && out.Stop == nil {
						t.Fatalf("expected host stop, got outcome=%+v err=%v", out, err)
					}
				})
			}
		}
	}
}
