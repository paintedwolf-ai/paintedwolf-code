package textutil

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
)

type xargsNext struct {
	argv    commandprogram.Fields
	err     error
	release func()
}

func (x xargsRun) parseBatches(ctx context.Context, activity *commandprogram.ExecutionWait, batcher *xargsBatcher, handoff *xargsHandoff) {
	defer handoff.parsed()
	for {
		argv, err := batcher.next()
		if errors.Is(err, io.EOF) {
			return
		}
		var release func()
		if err == nil {
			size := int64(128 * len(argv))
			for _, word := range argv {
				size += int64(len(word.Value))
			}
			release, err = x.inv.ports.Memory.Reserve(ctx, size)
		}
		if sendErr := handoff.publish(ctx, activity, xargsNext{argv: argv, err: err, release: release}); sendErr != nil {
			if release != nil {
				release()
			}
			return
		}
		if err != nil {
			return
		}
	}
}

// execute overlaps bounded input parsing with active children. Finished
// parallel batches are delivered in order even while the input producer waits.
func (x xargsRun) execute(input *xargsInput, plan xargsPlan) error {
	batcher, err := newXargsBatcher(input, plan)
	if err != nil {
		return err
	}
	ctx := x.inv.ctx
	childCtx, cancelChildren := context.WithCancelCause(ctx)
	parserCtx, stopParser := context.WithCancel(ctx)
	input.ctx = parserCtx
	handoff := newXargsHandoff(x.inv.request.Wait)
	next := handoff.next
	parserActivity, finishParser := x.inv.request.Wait.Fork()
	input.reader.Reset(contextReader{ctx: parserCtx, r: x.inv.streams.WithActivity(parserActivity).Input})
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		defer finishParser()
		x.parseBatches(parserCtx, parserActivity, batcher, handoff)
	}()
	var active []*batchRun
	held := map[*batchRun]func(){}
	defer func() {
		stopParser()
		cancelChildren(errBatchDeliveryStopped)
		workers.Wait()
		for item := range handoff.next {
			if item.release != nil {
				item.release()
			}
		}
		for _, run := range active {
			held[run]()
			if run.out != nil {
				run.out.release()
				run.err.release()
			}
		}
	}()
	var inputErr, deliveryErr error
	var outcome batchOutcome
	for next != nil || len(active) > 0 {
		incoming := next
		if len(active) >= plan.parallel {
			incoming = nil
		}
		var stopped <-chan struct{}
		if incoming != nil {
			stopped = handoff.stopped
		}
		var done <-chan struct{}
		if len(active) > 0 {
			done = active[0].done
		}
		unblock, err := handoff.block(ctx, incoming, done)
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			unblock()
			return ctx.Err()
		case <-stopped:
			unblock()
			next = nil
			stopParser()
		case item, open := <-incoming:
			unblock()
			if !open {
				next = nil
				continue
			}
			if !handoff.admit() {
				if item.release != nil {
					item.release()
				}
				continue
			}
			if item.err != nil {
				inputErr, next = item.err, nil
				continue
			}
			if x.inv.request.Nested == nil {
				if item.release != nil {
					item.release()
				}
				return unsupported(x.inv, item.argv[0], "a program runtime that dispatches xargs batches")
			}
			run := &batchRun{argv: item.argv, done: make(chan struct{})}
			held[run] = item.release
			if plan.parallel > 1 {
				run.out, run.err = newMeteredBuffer(x.inv), newMeteredBuffer(x.inv)
			}
			active = append(active, run)
			childActivity, finishChild := x.inv.request.Wait.Fork()
			parent := x.inv.request
			parent.Wait = childActivity
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer finishChild()
				streams := commandprogram.Streams{Input: commandprogram.NullInput(), Output: x.inv.out, Error: x.inv.streams.Error}
				if run.out != nil {
					streams.Output, streams.Error = run.out, run.err
				}
				streams = streams.WithActivity(childActivity)
				if err := x.trace(streams.Error, run.argv); err != nil {
					run.traceErr = err
					handoff.childDone(run.done, true)
					return
				}
				result, err := x.inv.request.Nested.RunNested(childCtx, parent, run.argv, x.environment(), streams)
				run.outcome = completedBatch(childCtx, result, err)
				handoff.childDone(run.done, run.outcome.stopsAdmission())
			}()
		case <-done:
			unblock()
			run := active[0]
			if deliveryErr == nil || run.outcome.stopped != nil {
				outcome.include(run.outcome)
			}
			if run.traceErr != nil {
				if deliveryErr == nil {
					deliveryErr = run.traceErr
				}
			} else if run.out != nil {
				if err := x.deliver(run); err != nil && deliveryErr == nil {
					deliveryErr = err
				}
			}
			if run.out != nil {
				run.out.release()
				run.err.release()
			}
			held[run]()
			delete(held, run)
			active[0] = nil
			active = active[1:]
			if deliveryErr != nil || errors.Is(run.outcome.failure, commandprogram.ErrConsumerClosed) {
				cancelChildren(errBatchDeliveryStopped)
				next = nil
			}
		}
	}
	x.inv.status, x.inv.stoppedBatch = outcome.status, outcome.stopped
	if deliveryErr != nil {
		return batchFailure(outcome.failure, deliveryErr)
	}
	if outcome.stopsAdmission() {
		return outcome.failure
	}
	return inputErr
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	if rc, ok := c.r.(interface {
		ReadContext(context.Context, []byte) (int, error)
	}); ok {
		return rc.ReadContext(c.ctx, p)
	}
	return c.r.Read(p)
}
