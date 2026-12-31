package commandprogram

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

type procSubstTestDispatch struct {
	Dispatch
	handlers map[string]func(context.Context, OperationRequest, Streams) (toolcontract.ProducerResult, error)
}

func (d *procSubstTestDispatch) Fork(ctx context.Context) (Dispatch, func(), error) {
	forked, release, err := d.Dispatch.Fork(ctx)
	if err != nil {
		return nil, nil, err
	}
	return &procSubstTestDispatch{Dispatch: forked, handlers: d.handlers}, release, nil
}

func (d *procSubstTestDispatch) Invoke(ctx context.Context, req OperationRequest, streams Streams) (CallOutcome, error) {
	if res, err, ok := d.handle(ctx, req, streams); ok {
		return Produced(res, err)
	}
	return d.Dispatch.Invoke(ctx, req, streams)
}

func (d *procSubstTestDispatch) Launch(ctx context.Context, req OperationRequest, streams Streams) (CallOutcome, error) {
	if res, err, ok := d.handle(ctx, req, streams); ok {
		return Produced(res, err)
	}
	return d.Dispatch.Launch(ctx, req, streams)
}

func (d *procSubstTestDispatch) handle(ctx context.Context, req OperationRequest, streams Streams) (toolcontract.ProducerResult, error, bool) {
	if len(req.Argv) == 0 {
		return toolcontract.ProducerResult{}, nil, false
	}
	h, ok := d.handlers[req.Argv[0].Value]
	if !ok {
		return toolcontract.ProducerResult{}, nil, false
	}
	if req.StreamPreparation != nil {
		var err error
		streams, err = req.StreamPreparation.PrepareStreams(ctx)
		if err != nil {
			return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err, true
		}
	}
	res, err := h(ctx, req, streams)
	return res, err, true
}

type testExecutorClosure struct{ err error }

func (e testExecutorClosure) Error() string                 { return e.err.Error() }
func (e testExecutorClosure) Unwrap() error                 { return e.err }
func (e testExecutorClosure) ExpectedConsumerClosure() bool { return true }

func openFirstProcSubst(req OperationRequest) (io.ReadCloser, error) {
	if len(req.Argv) < 2 {
		return nil, fmt.Errorf("missing process substitution argument")
	}
	sub := req.Argv[1].ProcessSubstitution()
	if sub == nil {
		return nil, fmt.Errorf("argument is not a process substitution")
	}
	rc, ok := sub.OpenReader()
	if !ok {
		return nil, fmt.Errorf("process substitution reader unavailable")
	}
	return rc, nil
}

func TestProcessSubstitutionStopAndCloseOrders(t *testing.T) {
	t.Parallel()

	t.Run("consumer closes stream then program stops", func(t *testing.T) {
		t.Parallel()
		f := newEvalFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		holding := make(chan struct{})
		consumerDone := make(chan struct{})
		handlers := map[string]func(context.Context, OperationRequest, Streams) (toolcontract.ProducerResult, error){
			"readfirst": func(ctx context.Context, req OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
				rc, err := openFirstProcSubst(req)
				if err != nil {
					return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
				}
				buf := make([]byte, 6)
				_, _ = io.ReadFull(rc, buf)
				<-holding
				_ = rc.Close()
				close(consumerDone)
				<-ctx.Done()
				return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
			},
			"hold": func(ctx context.Context, _ OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
				close(holding)
				<-ctx.Done()
				return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
			},
		}
		f.ports.Dispatch = &procSubstTestDispatch{Dispatch: f.ports.Dispatch, handlers: handlers}

		go func() {
			<-holding
			<-consumerDone
			cancel()
		}()

		source := "readfirst <(echo first; hold; echo second); echo after"
		out, err := f.run(t, ctx, source)
		if err == nil && out.Stop == nil {
			t.Fatalf("expected stop when program stopped after consumer closed stream, got outcome=%+v", out)
		}
		if out.Stop == nil || out.Stop.Kind != StopInterrupted {
			t.Fatalf("stop = %+v, want %s", out.Stop, StopInterrupted)
		}
		got := unstartedTexts(t, source, out.Starts.Unstarted())
		want := []string{"echo second", "echo after"}
		if !slices.Equal(got, want) {
			t.Fatalf("unstarted = %q, want %q", got, want)
		}
	})

	t.Run("program stops while consumer reads then consumer closes", func(t *testing.T) {
		t.Parallel()
		f := newEvalFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		holding := make(chan struct{})
		reading := make(chan struct{})
		handlers := map[string]func(context.Context, OperationRequest, Streams) (toolcontract.ProducerResult, error){
			"readfirst": func(ctx context.Context, req OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
				rc, err := openFirstProcSubst(req)
				if err != nil {
					return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
				}
				buf := make([]byte, 6)
				_, _ = io.ReadFull(rc, buf)
				<-holding
				close(reading)
				<-ctx.Done()
				_ = rc.Close()
				return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
			},
			"hold": func(ctx context.Context, _ OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
				close(holding)
				<-ctx.Done()
				return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
			},
		}
		f.ports.Dispatch = &procSubstTestDispatch{Dispatch: f.ports.Dispatch, handlers: handlers}

		go func() {
			<-holding
			<-reading
			cancel()
		}()

		source := "readfirst <(echo first; hold; echo second); echo after"
		out, err := f.run(t, ctx, source)
		if err == nil && out.Stop == nil {
			t.Fatalf("expected stop when program stopped before consumer closed stream, got outcome=%+v", out)
		}
		if out.Stop == nil || out.Stop.Kind != StopInterrupted {
			t.Fatalf("stop = %+v, want %s", out.Stop, StopInterrupted)
		}
		got := unstartedTexts(t, source, out.Starts.Unstarted())
		want := []string{"echo second", "echo after"}
		if !slices.Equal(got, want) {
			t.Fatalf("unstarted = %q, want %q", got, want)
		}
	})

	t.Run("consumer closes stream without program stop continues program", func(t *testing.T) {
		t.Parallel()
		f := newEvalFixture(t)
		closed := make(chan struct{})
		handlers := map[string]func(context.Context, OperationRequest, Streams) (toolcontract.ProducerResult, error){
			"readfirst": func(_ context.Context, req OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
				rc, err := openFirstProcSubst(req)
				if err != nil {
					return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
				}
				buf := make([]byte, 6)
				_, _ = io.ReadFull(rc, buf)
				_ = rc.Close()
				close(closed)
				return completedOutcome(0), nil
			},
			"writeclosed": func(_ context.Context, _ OperationRequest, streams Streams) (toolcontract.ProducerResult, error) {
				<-closed
				_, err := io.WriteString(streams.Output, "more\n")
				if err != nil {
					return toolcontract.ProducerResult{Status: 141, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, err
				}
				return completedOutcome(0), nil
			},
		}
		f.ports.Dispatch = &procSubstTestDispatch{Dispatch: f.ports.Dispatch, handlers: handlers}

		source := "readfirst <(echo first; writeclosed; echo second); echo after"
		out, err := f.run(t, t.Context(), source)
		if err != nil || out.Stop != nil {
			t.Fatalf("unexpected stop on consumer closure: outcome=%+v err=%v", out, err)
		}
		if !strings.Contains(f.stdout.String(), "after\n") {
			t.Fatalf("stdout = %q, want after to run", f.stdout.String())
		}
		if got := out.Starts.Unstarted(); len(got) != 0 {
			t.Fatalf("unstarted = %q, want empty", unstartedTexts(t, source, got))
		}
	})
}

func TestProcessSubstitutionNestedCancelCause(t *testing.T) {
	t.Parallel()

	t.Run("nested consumer closure continues program", func(t *testing.T) {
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
			"relay": func(_ context.Context, req OperationRequest, streams Streams) (toolcontract.ProducerResult, error) {
				rc, err := openFirstProcSubst(req)
				if err != nil {
					return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
				}
				defer func() { _ = rc.Close() }()
				buf := make([]byte, 2)
				_, _ = io.ReadFull(rc, buf)
				_, _ = streams.Output.Write(buf)
				<-holding
				<-outerClosed
				if _, err := io.WriteString(streams.Output, "more\n"); err != nil {
					return toolcontract.ProducerResult{Status: 141, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, testExecutorClosure{err: err}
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

		source := "readfirst <(relay <(echo a; hold)); echo after"
		out, err := f.run(t, t.Context(), source)
		if err != nil || out.Stop != nil {
			t.Fatalf("unexpected stop on nested consumer closure: outcome=%+v err=%v", out, err)
		}
		if !strings.Contains(f.stdout.String(), "after\n") {
			t.Fatalf("stdout = %q, want after to run", f.stdout.String())
		}
		if got := out.Starts.Unstarted(); len(got) != 0 {
			t.Fatalf("unstarted = %q, want empty", unstartedTexts(t, source, got))
		}
	})

	t.Run("nested real program stop lists everything left", func(t *testing.T) {
		t.Parallel()
		f := newEvalFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		holding := make(chan struct{})
		outerClosed := make(chan struct{})
		handlers := map[string]func(context.Context, OperationRequest, Streams) (toolcontract.ProducerResult, error){
			"readfirst": func(ctx context.Context, req OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
				rc, err := openFirstProcSubst(req)
				if err != nil {
					return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
				}
				buf := make([]byte, 2)
				_, _ = io.ReadFull(rc, buf)
				<-holding
				_ = rc.Close()
				close(outerClosed)
				<-ctx.Done()
				return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
			},
			"relay": func(ctx context.Context, req OperationRequest, streams Streams) (toolcontract.ProducerResult, error) {
				rc, err := openFirstProcSubst(req)
				if err != nil {
					return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
				}
				defer func() { _ = rc.Close() }()
				buf := make([]byte, 2)
				_, _ = io.ReadFull(rc, buf)
				_, _ = streams.Output.Write(buf)
				<-ctx.Done()
				return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
			},
			"hold": func(ctx context.Context, _ OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
				close(holding)
				<-ctx.Done()
				return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
			},
		}
		f.ports.Dispatch = &procSubstTestDispatch{Dispatch: f.ports.Dispatch, handlers: handlers}

		go func() {
			<-holding
			<-outerClosed
			cancel()
		}()

		source := "readfirst <(relay <(echo a; hold; echo inner_after); echo outer_after); echo after"
		out, err := f.run(t, ctx, source)
		if err == nil && out.Stop == nil {
			t.Fatalf("expected stop on nested program stop, got outcome=%+v", out)
		}
		if out.Stop == nil || out.Stop.Kind != StopInterrupted {
			t.Fatalf("stop = %+v, want %s", out.Stop, StopInterrupted)
		}
		got := unstartedTexts(t, source, out.Starts.Unstarted())
		want := []string{"echo inner_after", "echo outer_after", "echo after"}
		if !slices.Equal(got, want) {
			t.Fatalf("unstarted = %q, want %q", got, want)
		}
	})
}

func TestProcessSubstitutionInPipelineConsumerClosure(t *testing.T) {
	t.Parallel()

	t.Run("inner stream in pipeline stage whose reader ends early", func(t *testing.T) {
		t.Parallel()
		f := newEvalFixture(t)
		holding := make(chan struct{})
		readerDone := make(chan struct{})
		handlers := map[string]func(context.Context, OperationRequest, Streams) (toolcontract.ProducerResult, error){
			"readpipe": func(_ context.Context, _ OperationRequest, streams Streams) (toolcontract.ProducerResult, error) {
				buf := make([]byte, 2)
				_, _ = io.ReadFull(streams.Input, buf)
				close(readerDone)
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
				<-holding
				<-readerDone
				if _, err := io.WriteString(streams.Output, "more\n"); err != nil {
					return toolcontract.ProducerResult{Status: 141, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, testExecutorClosure{err: err}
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

		source := "relay <(echo a; hold) | readpipe; echo after"
		out, err := f.run(t, t.Context(), source)
		if err != nil || out.Stop != nil {
			t.Fatalf("unexpected stop when pipeline reader ended early: outcome=%+v err=%v", out, err)
		}
		if !strings.Contains(f.stdout.String(), "after\n") {
			t.Fatalf("stdout = %q, want after to run", f.stdout.String())
		}
		if got := out.Starts.Unstarted(); len(got) != 0 {
			t.Fatalf("unstarted = %q, want empty", unstartedTexts(t, source, got))
		}
	})
}
