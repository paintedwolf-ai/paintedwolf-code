package commandprogram

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// arrivalRefusals names the code each refusing owner in a program stops with.
var arrivalRefusals = map[string]policycode.Code{
	"A": policycode.ToolNotOffered,
	"B": policycode.WritePathDenied,
	"C": policycode.CommandLimitExceeded,
}

// arrivalDispatch admits gated children in a fixed arrival order. No gated
// child proceeds until all of them have entered, so none can be stopped before
// it arrives; then each waits until the one before it has returned from its
// owner. "refuse X" is an owner refusing with arrivalRefusals[X]. Gated
// children write nothing, since a pipe write returns only once its consumer
// reads.
type arrivalDispatch struct {
	inner Dispatch
	run   *arrivals
}

type arrivals struct {
	mu         sync.Mutex
	entered    sync.WaitGroup
	done       map[string]chan struct{}
	order      []string
	dispatched map[string]string
}

func (a *arrivals) gate(ctx context.Context, key string) (func(), error) {
	a.mu.Lock()
	var prev chan struct{}
	for i, k := range a.order {
		if k == key && i > 0 {
			prev = a.done[a.order[i-1]]
		}
	}
	done := a.done[key]
	a.mu.Unlock()
	if done == nil {
		return func() {}, nil
	}
	a.entered.Done()
	all := make(chan struct{})
	go func() { a.entered.Wait(); close(all) }()
	select {
	case <-all:
	case <-ctx.Done():
		return func() { close(done) }, ctx.Err()
	}
	if prev != nil {
		select {
		case <-prev:
		case <-ctx.Done():
			return func() { close(done) }, ctx.Err()
		}
	}
	return func() { close(done) }, nil
}

func (d *arrivalDispatch) Files() FrameFiles {
	return d.inner.Files()
}

func (d *arrivalDispatch) Fork(ctx context.Context) (Dispatch, func(), error) {
	inner, release, err := d.inner.Fork(ctx)
	return &arrivalDispatch{inner: inner, run: d.run}, release, err
}

func (d *arrivalDispatch) Invoke(ctx context.Context, request OperationRequest, streams Streams) (CallOutcome, error) {
	finish, err := d.run.gate(ctx, strings.Join(request.Argv.Values(), " "))
	defer finish()
	if err != nil {
		return CallOutcome{Producer: toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}}, err
	}
	return d.inner.Invoke(ctx, request, streams)
}

func (d *arrivalDispatch) Launch(ctx context.Context, request OperationRequest, streams Streams) (CallOutcome, error) {
	argv := request.Argv.Values()
	key := strings.Join(argv, " ")
	finish, err := d.run.gate(ctx, key)
	defer finish()
	if err != nil {
		return CallOutcome{Producer: toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}}, err
	}
	if len(argv) == 2 && argv[0] == "refuse" {
		d.run.mu.Lock()
		d.run.dispatched[key] = request.Invocation.Identity.ExecutionID
		d.run.mu.Unlock()
		return CallOutcome{Producer: toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerRefused, StopCode: arrivalRefusals[argv[1]], EffectCertainty: toolcontract.EffectNone}}, &codedError{arrivalRefusals[argv[1]]}
	}
	return d.inner.Launch(ctx, request, streams)
}

func (d *arrivalDispatch) InvokeEvaluator(ctx context.Context, request OperationRequest, streams Streams, body func(context.Context, Streams) (toolcontract.ProducerResult, error)) (CallOutcome, error) {
	return d.inner.InvokeEvaluator(ctx, request, streams, body)
}

func permutations(keys []string) [][]string {
	if len(keys) <= 1 {
		return [][]string{append([]string(nil), keys...)}
	}
	var out [][]string
	for i := range keys {
		rest := append(append([]string(nil), keys[:i]...), keys[i+1:]...)
		for _, tail := range permutations(rest) {
			out = append(out, append([]string{keys[i]}, tail...))
		}
	}
	return out
}

// A pipeline's stages admit independently of one another, so the stop a
// program reports is a function of its source and authority alone: every
// stage reaches its own admission whichever sibling refuses first, and the
// leftmost refused stage is the program's stop.
func TestPipelineStopIsIndependentOfStageArrivalOrder(t *testing.T) {
	for _, tc := range []struct {
		program string
		gated   []string
		refused []string
	}{
		{program: "refuse A | refuse B", gated: []string{"refuse A", "refuse B"}, refused: []string{"refuse A", "refuse B"}},
		{program: "refuse A | refuse B | refuse C", gated: []string{"refuse A", "refuse B", "refuse C"}, refused: []string{"refuse A", "refuse B", "refuse C"}},
		{program: "cd x | refuse B | refuse C", gated: []string{"cd x", "refuse B", "refuse C"}, refused: []string{"refuse B", "refuse C"}},
		{program: "{ cd x; refuse A; } | refuse B", gated: []string{"cd x", "refuse B"}, refused: []string{"refuse A", "refuse B"}},
		{program: "refuse A | { cd x; refuse B; }", gated: []string{"refuse A", "cd x"}, refused: []string{"refuse A", "refuse B"}},
	} {
		for _, order := range permutations(tc.gated) {
			t.Run(tc.program+"/"+strings.Join(order, ","), func(t *testing.T) {
				f := newEvalFixture(t)
				run := &arrivals{done: map[string]chan struct{}{}, order: order, dispatched: map[string]string{}}
				for _, key := range order {
					run.done[key] = make(chan struct{})
				}
				run.entered.Add(len(order))
				f.ports.Dispatch = &arrivalDispatch{inner: f.ports.Dispatch, run: run}
				out, _ := f.run(t, t.Context(), tc.program+"; echo after")
				for _, key := range tc.refused {
					if _, ok := run.dispatched[key]; !ok {
						t.Fatalf("%s never reached admission; dispatched %v", key, run.dispatched)
					}
				}
				leftmost := tc.refused[0]
				if out.Stop == nil || out.Stop.Kind != StopAuthority || out.Stop.ExecutionID != run.dispatched[leftmost] || out.Stop.Result.StopCode != arrivalRefusals[strings.TrimPrefix(leftmost, "refuse ")] {
					t.Fatalf("stop = %+v, want %s (execution %s)", out.Stop, leftmost, run.dispatched[leftmost])
				}
				for _, argv := range f.log.argv() {
					if argv == "echo after" {
						t.Fatal("statement after a stopped pipeline was admitted")
					}
				}
			})
		}
	}
}
