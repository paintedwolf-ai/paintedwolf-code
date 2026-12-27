//go:build darwin || linux

package textutil

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

type orderedBatches struct {
	first, last chan struct{}
	settle      chan struct{}
	firstStatus int
	second      toolcontract.ProducerResult
	cause       error
	extra       bool
}

func (b *orderedBatches) RunNested(ctx context.Context, _ commandprogram.OperationRequest, argv commandprogram.Fields, _ map[string]string, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
	name := argv[len(argv)-1].Value
	status := 0
	switch name {
	case "one":
		<-b.first
		status = b.firstStatus
	case "two":
		<-b.settle
		_, _ = io.WriteString(streams.Error, name)
		return b.second, b.cause
	case "three":
		select {
		case <-b.last:
		case <-ctx.Done():
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectUnknown}, ctx.Err()
		}
	default:
		b.extra = true
	}
	_, _ = io.WriteString(streams.Error, name)
	return toolcontract.ProducerResult{Status: status, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: status == 0, EffectCertainty: toolcontract.EffectNone}, nil
}

func TestXargsParallelAdmissionAndDelivery(t *testing.T) {
	denied := errors.New("denied batch")
	stop := toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerRefused, StopCode: policycode.WritePathDenied, EffectCertainty: toolcontract.EffectNone}
	for _, tc := range []struct {
		name          string
		first, second int
		refused       bool
		want          int
		extra         bool
	}{
		{"denial after exit 255", 255, 0, true, 2, false},
		{"denial alone", 0, 0, true, 2, false},
		{"later exit 255", 0, 255, false, 124, false},
		{"ordinary failure", 0, 7, false, 123, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			request, release := h.bind("xargs -n1 -P4 echo")
			synctest.Test(t, func(t *testing.T) {
				b := &orderedBatches{first: make(chan struct{}), last: make(chan struct{}), settle: make(chan struct{})}
				b.second = toolcontract.ProducerResult{Status: tc.second, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}
				b.firstStatus = tc.first
				if tc.refused {
					b.second, b.cause = stop, denied
				}
				request.Nested = b
				builtin := h.owners.Builtins(h.ports())["xargs"]
				budget, err := commandprogram.NewByteBudget("stream_bytes", 1<<20)
				testutil.FailErr(t, "create byte budget", err)
				pipe, err := commandprogram.NewBytePipe(t.Context(), budget, nil)
				testutil.FailErr(t, "create byte pipe", err)
				var stderr bytes.Buffer
				done := make(chan run, 1)
				go func() {
					result, err := builtin.Invoke(t.Context(), request, commandprogram.Streams{Input: pipe.ConsumerEnd(), Output: io.Discard, Error: &stderr})
					_ = pipe.CloseConsumer()
					done <- run{result: result, err: err}
				}()
				go func() {
					_, _ = io.WriteString(pipe, "one\ntwo\nthree\n")
				}()
				synctest.Wait()
				close(b.settle)
				synctest.Wait()
				go func() {
					_, _ = io.WriteString(pipe, "four\n")
					_ = pipe.CloseProducer(nil)
				}()
				synctest.Wait()
				close(b.first)
				synctest.Wait()
				close(b.last)
				got := <-done
				want := "onetwothree"
				if tc.extra {
					want += "four"
				}
				if b.extra != tc.extra || stderr.String() != want {
					t.Errorf("extra admission=%v, delivered %q, want %q", b.extra, stderr.String(), want)
				}
				if got.result.Status != tc.want || (tc.refused && (got.result != stop || !errors.Is(got.err, denied))) || (!tc.refused && got.err != nil) {
					t.Errorf("result %+v, error %v", got.result, got.err)
				}
			})
			release()
			if used := h.memory.InUse().Working; used != 0 {
				t.Fatalf("retained %d working bytes", used)
			}
		})
	}
}
