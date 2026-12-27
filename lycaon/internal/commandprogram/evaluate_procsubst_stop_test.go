package commandprogram

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestProcessSubstitutionStopAndCloseOrders(t *testing.T) {
	t.Parallel()

	t.Run("consumer closes stream then program stops", func(t *testing.T) {
		t.Parallel()
		f := newEvalFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		holding := make(chan struct{})
		consumerDone := make(chan struct{})
		f.dispatch.handlers["readfirst"] = func(ctx context.Context, req OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
			rc, err := req.ProcessSubstitutions[0].OpenRead()
			if err != nil {
				return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
			}
			buf := make([]byte, 6)
			_, _ = io.ReadFull(rc, buf)
			_ = rc.Close()
			close(consumerDone)
			return completedOutcome(0), nil
		}
		f.dispatch.handlers["hold"] = func(ctx context.Context, _ OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
			close(holding)
			<-ctx.Done()
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
		}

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
		f.dispatch.handlers["readfirst"] = func(ctx context.Context, req OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
			rc, err := req.ProcessSubstitutions[0].OpenRead()
			if err != nil {
				return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
			}
			buf := make([]byte, 6)
			_, _ = io.ReadFull(rc, buf)
			close(reading)
			<-ctx.Done()
			_ = rc.Close()
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
		}
		f.dispatch.handlers["hold"] = func(ctx context.Context, _ OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
			close(holding)
			<-ctx.Done()
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
		}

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
		f.dispatch.handlers["readfirst"] = func(_ context.Context, req OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
			rc, err := req.ProcessSubstitutions[0].OpenRead()
			if err != nil {
				return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
			}
			buf := make([]byte, 6)
			_, _ = io.ReadFull(rc, buf)
			_ = rc.Close()
			close(closed)
			return completedOutcome(0), nil
		}
		f.dispatch.handlers["writeclosed"] = func(_ context.Context, _ OperationRequest, streams Streams) (toolcontract.ProducerResult, error) {
			<-closed
			_, err := io.WriteString(streams.Output, "more\n")
			if err != nil {
				return toolcontract.ProducerResult{Status: 141, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, err
			}
			return completedOutcome(0), nil
		}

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
