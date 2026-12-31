package commandprogram

import (
	"errors"
	"io"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestTypedPipeAcceptAfterCloseDoesNotChargeBudgetOrCompletion(t *testing.T) {
	ctx := t.Context()
	budget, err := NewByteBudget("stream_throughput_bytes", 1024)
	testutil.FailErr(t, "new byte budget", err)
	pipe, err := NewBytePipe(ctx, budget, nil)
	testutil.FailErr(t, "new byte pipe", err)
	pipe.EnableStageNegotiation()

	consDone := make(chan struct{})
	go func() {
		defer close(consDone)
		_, _ = (pipeConsumer{pipe: pipe}).NegotiateTypedConsumer(ctx, TypedPipeConsumerSpec{
			Consumer:       "fzf",
			Delimiter:      '\n',
			RequiredSubseq: "abc",
		})
	}()

	sender, ok := pipe.NegotiateTypedProducer(ctx, TypedPipeProducerSpec{
		Producer:  "rg_files",
		Delimiter: '\n',
	})
	if !ok {
		t.Fatal("expected producer rendezvous to succeed")
	}

	// Consumer closes BEFORE producer calls Accept.
	testutil.FailErr(t, "close consumer", pipe.CloseConsumer())
	<-consDone

	acceptErr := sender.Accept(TypedPipePlan{
		Mode:         "indexed_rg_fzf",
		LogicalBytes: 512,
	})
	if !errors.Is(acceptErr, io.ErrClosedPipe) {
		t.Fatalf("Accept after close err = %v, want io.ErrClosedPipe", acceptErr)
	}
	if pipe.completion.InputBytes != 0 || pipe.completion.EmittedBytes != 0 {
		t.Fatalf("Accept after close mutated completion: %+v", pipe.completion)
	}
	if budget.Used() != 0 {
		t.Fatalf("Accept after close charged budget: used=%d", budget.Used())
	}
}

func TestTypedPipeAcceptBudgetOverflowDeclinesWithoutMutatingCompletion(t *testing.T) {
	ctx := t.Context()
	budget, err := NewByteBudget("stream_throughput_bytes", 100)
	testutil.FailErr(t, "new byte budget", err)
	pipe, err := NewBytePipe(ctx, budget, nil)
	testutil.FailErr(t, "new byte pipe", err)
	pipe.EnableStageNegotiation()

	var consOK bool
	consDone := make(chan struct{})
	go func() {
		defer close(consDone)
		_, consOK = (pipeConsumer{pipe: pipe}).NegotiateTypedConsumer(ctx, TypedPipeConsumerSpec{
			Consumer:       "fzf",
			Delimiter:      '\n',
			RequiredSubseq: "abc",
		})
	}()

	sender, ok := pipe.NegotiateTypedProducer(ctx, TypedPipeProducerSpec{
		Producer:  "rg_files",
		Delimiter: '\n',
	})
	if !ok {
		t.Fatal("expected producer rendezvous to succeed")
	}

	acceptErr := sender.Accept(TypedPipePlan{
		Mode:         "indexed_rg_fzf",
		LogicalBytes: 200,
	})
	if acceptErr == nil {
		t.Fatal("expected Accept over budget to fail")
	}
	<-consDone
	if consOK {
		t.Fatal("expected consumer to observe decline on budget overflow")
	}
	if pipe.completion.InputBytes != 0 || pipe.completion.EmittedBytes != 0 {
		t.Fatalf("failed Accept mutated completion: %+v", pipe.completion)
	}
}
