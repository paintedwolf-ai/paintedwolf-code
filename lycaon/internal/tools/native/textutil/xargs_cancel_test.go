//go:build darwin || linux

package textutil

import (
	"bufio"
	"context"
	"errors"
	"fmt"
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
	first                 *strings.Reader
	blocked, canceled     chan struct{}
	closed                bool
	blockOnce, cancelOnce sync.Once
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
	secondMode                   string
	secondErr                    error
	secondStarted, secondStopped chan struct{}
}

func (r *heldXargsChildren) RunNested(ctx context.Context, _ commandprogram.OperationRequest, argv commandprogram.Fields, _ map[string]string, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
	if argv[len(argv)-1].Value == "two" {
		close(r.secondStarted)
		<-ctx.Done()
		close(r.secondStopped)
		switch r.secondMode {
		case "refused":
			return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerRefused, StopCode: policycode.WritePathDenied, EffectCertainty: toolcontract.EffectNone}, r.secondErr
		case "failed":
			return toolcontract.ProducerResult{Status: 7, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectCompleted}, r.secondErr
		case "canceled before its owner":
			return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectUnknown}, fmt.Errorf("admit child: %w", ctx.Err())
		default:
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, StopCode: policycode.ToolOwnerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
		}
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
		name       string
		parallel   int
		secondMode string
	}{
		{"serial", 1, ""},
		{"interrupted sibling", 2, ""},
		{"sibling interrupted before its owner", 2, "canceled before its owner"},
		{"independent refusal", 2, "refused"},
		{"independent failure", 2, "failed"},
	} {
		parallel := tc.parallel
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			text := "one\n"
			if parallel == 2 {
				text += "two\n"
			}
			secondErr := errors.New("independent " + tc.secondMode)
			input := &heldXargsInput{first: strings.NewReader(text), blocked: make(chan struct{}), canceled: make(chan struct{})}
			children := &heldXargsChildren{secondMode: tc.secondMode, secondErr: secondErr, input: input, parallel: parallel, secondStarted: make(chan struct{}), secondStopped: make(chan struct{})}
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
			switch tc.secondMode {
			case "", "canceled before its owner":
				stages := []commandprogram.PipelineStageOutcome{
					{ExecutionID: "xargs", Result: toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, RequiredInputComplete: true, Closure: commandprogram.NativeConsumerClosure(output, cause, "xargs", "head")},
					{ExecutionID: "head", Result: toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, RequiredInputComplete: true},
				}
				result, err := commandprogram.SettlePipeline("early", stages, &commandprogram.OutcomeLatch{})
				testutil.FailErr(t, "settle early consumer", err)
				if result.Status != 0 || !result.PublicationEligible {
					t.Fatalf("lost consumer closure: %+v", result)
				}
				if parallel == 1 {
					if inv.stoppedBatch == nil || inv.stoppedBatch.Terminal != toolcontract.ProducerFailed || !inv.stoppedBatch.StopCode.IsZero() {
						t.Fatalf("serial writer lost its pipe error: %+v", inv.stoppedBatch)
					}
				} else if inv.stoppedBatch != nil {
					t.Fatalf("cleanup changed the pipeline result: %+v", inv.stoppedBatch)
				}
			case "refused":
				if !errors.Is(cause, secondErr) {
					t.Fatalf("independent refusal error lost: %v", cause)
				}
				if inv.stoppedBatch == nil || inv.stoppedBatch.StopCode != policycode.WritePathDenied {
					t.Fatalf("independent refusal lost: %+v", inv.stoppedBatch)
				}
			case "failed":
				if !errors.Is(cause, secondErr) {
					t.Fatalf("independent failure error lost: %v", cause)
				}
				if inv.stoppedBatch == nil || inv.stoppedBatch.Terminal != toolcontract.ProducerFailed || inv.stoppedBatch.Status != 7 || inv.stoppedBatch.EffectCertainty != toolcontract.EffectCompleted {
					t.Fatalf("independent failure lost: %+v", inv.stoppedBatch)
				}
				stages := []commandprogram.PipelineStageOutcome{
					{ExecutionID: "xargs", Result: *inv.stoppedBatch, RequiredInputComplete: true, Closure: commandprogram.NativeConsumerClosure(output, cause, "xargs", "head")},
					{ExecutionID: "head", Result: toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, RequiredInputComplete: true},
				}
				result, err := commandprogram.SettlePipeline("early", stages, &commandprogram.OutcomeLatch{})
				testutil.FailErr(t, "settle independent failure", err)
				if result.Status != 7 || result.Complete || result.PublicationEligible {
					t.Fatalf("independent child failure settled as consumer closure: %+v", result)
				}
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
