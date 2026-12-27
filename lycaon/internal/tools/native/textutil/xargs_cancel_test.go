//go:build darwin || linux

package textutil

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/nativeutility"
)

type heldXargsInput struct {
	first                  *strings.Reader
	blocked, canceled      chan struct{}
	closed                 bool
	blockOnce, cancelOnce  sync.Once
}

func (r *heldXargsInput) Read(p []byte) (int, error) {
	return r.ReadContext(context.Background(), p)
}

func (r *heldXargsInput) ReadContext(ctx context.Context, p []byte) (int, error) {
	if r.first.Len() > 0 {
		return r.first.Read(p)
	}
	r.blockOnce.Do(func() { close(r.blocked) })
	<-ctx.Done()
	r.cancelOnce.Do(func() { close(r.canceled) })
	return 0, ctx.Err()
}

func (r *heldXargsInput) Close() error { r.closed = true; return nil }

type heldXargsChildren struct {
	input                        *heldXargsInput
	parallel                     int
	independent                  bool
	secondStarted, secondStopped chan struct{}
}

func (r *heldXargsChildren) RunNested(ctx context.Context, _ commandprogram.OperationRequest, argv commandprogram.Fields, _ map[string]string, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
	if argv[len(argv)-1].Value == "two" {
		close(r.secondStarted)
		<-ctx.Done()
		close(r.secondStopped)
		if r.independent {
			return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerRefused, StopCode: policycode.WritePathDenied, EffectCertainty: toolcontract.EffectNone}, errors.New("independent refusal")
		}
		return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, StopCode: policycode.ToolOwnerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
	}
	<-r.input.blocked
	if r.parallel > 1 {
		<-r.secondStarted
	}
	_, err := io.WriteString(streams.Output, "first\n")
	if err != nil {
		return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, err
	}
	return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, nil
}

func TestXargsEarlyConsumerClosesBlockedInputAndActiveChildren(t *testing.T) {
	for _, tc := range []struct {
		name     string
		parallel int
		denied   bool
	}{
		{"serial", 1, false},
		{"interrupted sibling", 2, false},
		{"independent refusal", 2, true},
	} {
		parallel := tc.parallel
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			text := "one\n"
			if parallel == 2 {
				text += "two\n"
			}
			input := &heldXargsInput{first: strings.NewReader(text), blocked: make(chan struct{}), canceled: make(chan struct{})}
			children := &heldXargsChildren{independent: tc.denied, input: input, parallel: parallel, secondStarted: make(chan struct{}), secondStopped: make(chan struct{})}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			inv := &invocation{ctx: ctx, owners: h.owners, ports: h.ports(), request: commandprogram.OperationRequest{Argv: commandprogram.Fields{{Value: "xargs"}}}, streams: commandprogram.Streams{Input: input, Error: io.Discard}}
			inv.request.Nested = children
			budget, err := commandprogram.NewByteBudget("fixture", 1024)
			testutil.FailErr(t, "open actual output endpoint", err)
			output, err := commandprogram.NewBytePipe(ctx, budget, nil)
			testutil.FailErr(t, "open actual output endpoint", err)
			testutil.FailErr(t, "close satisfied output consumer", output.CloseConsumer())
			inv.out = nativeutility.NewOutput(ctx, output, "stream_throughput_bytes", inv.limit("stream_throughput_bytes"))
			plan := xargsPlan{count: 1, parallel: parallel, maxChars: inv.limit("argv_bytes")}
			parser := &xargsInput{inv: inv, ctx: ctx, reader: bufio.NewReaderSize(input, 64<<10)}
			done := make(chan error, 1)
			go func() { done <- (xargsRun{inv: inv}).execute(parser, plan) }()
			cause := testutil.Receive(t, "the early-closed consumer ends execution", done)
			if !errors.Is(cause, commandprogram.ErrConsumerClosed) {
				t.Fatalf("early close: %v", cause)
			}
			if !tc.denied {
				stages := []commandprogram.PipelineStageOutcome{
					{ExecutionID: "xargs", Result: toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, RequiredInputComplete: true, Closure: commandprogram.NativeConsumerClosure(output, cause, "xargs", "head")},
					{ExecutionID: "head", Result: toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, RequiredInputComplete: true},
				}
				result, err := commandprogram.SettlePipeline("early", stages, &commandprogram.OutcomeLatch{})
				testutil.FailErr(t, "settle early consumer", err)
				if result.Status != 0 || !result.PublicationEligible {
					t.Fatalf("lost consumer closure: %+v", result)
				}
			}
			if tc.denied {
				if inv.stoppedBatch == nil || inv.stoppedBatch.StopCode != policycode.WritePathDenied {
					t.Fatalf("independent refusal lost: %+v", inv.stoppedBatch)
				}
			} else if parallel == 1 {
				if inv.stoppedBatch == nil || inv.stoppedBatch.Terminal != toolcontract.ProducerFailed || !inv.stoppedBatch.StopCode.IsZero() {
					t.Fatalf("serial writer lost its pipe error: %+v", inv.stoppedBatch)
				}
			} else if inv.stoppedBatch != nil {
				t.Fatalf("cleanup changed the pipeline result: %+v", inv.stoppedBatch)
			}
			select {
			case <-input.canceled:
			default:
				t.Fatal("blocked parser read was not canceled")
			}
			if input.closed {
				t.Fatal("xargs closed its borrowed input")
			}
			if parallel == 2 {
				select {
				case <-children.secondStopped:
				default:
					t.Fatal("active child was not canceled and joined")
				}
			}
			inv.close()
			if h.memory.InUse().Working != 0 {
				t.Fatal("xargs retained working admission")
			}
		})
	}
}
