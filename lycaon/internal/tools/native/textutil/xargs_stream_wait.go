package textutil

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
)

// xargsHandoff joins the bounded parser queue, child completions and evaluator
// activity facts. Queued input and completed children make the dispatcher runnable.
type xargsHandoff struct {
	mu                               sync.Mutex
	activity                         *commandprogram.ExecutionWait
	next                             chan xargsNext
	space, stopped                   chan struct{}
	closed                           bool
	waitingInput                     bool
	waitingChild                     <-chan struct{}
	dispatcherUnblock, parserUnblock func()
}

func newXargsHandoff(activity *commandprogram.ExecutionWait) *xargsHandoff {
	return &xargsHandoff{activity: activity, next: make(chan xargsNext, 1), space: make(chan struct{}, 1), stopped: make(chan struct{})}
}
func clearXargsWait(unblock *func()) {
	if *unblock != nil {
		(*unblock)()
		*unblock = nil
	}
}
func (h *xargsHandoff) publish(ctx context.Context, activity *commandprogram.ExecutionWait, item xargsNext) error {
	for {
		h.mu.Lock()
		select {
		case h.next <- item:
			if h.waitingInput {
				clearXargsWait(&h.dispatcherUnblock)
			}
			clearXargsWait(&h.parserUnblock)
			h.mu.Unlock()
			return nil
		default:
		}
		var err error
		h.parserUnblock, err = activity.Block(ctx, commandprogram.WaitState{})
		h.mu.Unlock()
		if err != nil {
			return err
		}
		select {
		case <-h.space:
		case <-ctx.Done():
			return ctx.Err()
		}
		h.mu.Lock()
		clearXargsWait(&h.parserUnblock)
		h.mu.Unlock()
	}
}
func (h *xargsHandoff) parsed() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.waitingInput {
		clearXargsWait(&h.dispatcherUnblock)
	}
	clearXargsWait(&h.parserUnblock)
	h.closed = true
	close(h.next)
}

// Receiving queued input and admitting it are separate. A completed child
// can close admission even when the dispatcher selected the queued item.
func (h *xargsHandoff) admit() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopping() {
		return false
	}
	clearXargsWait(&h.parserUnblock)
	select {
	case h.space <- struct{}{}:
	default:
	}
	return true
}
func (h *xargsHandoff) stopping() bool {
	select {
	case <-h.stopped:
		return true
	default:
		return false
	}
}
func (h *xargsHandoff) childDone(done chan struct{}, stop bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if stop && !h.stopping() {
		close(h.stopped)
		if h.waitingInput {
			clearXargsWait(&h.dispatcherUnblock)
		}
	}
	close(done)
	if h.waitingChild == done {
		clearXargsWait(&h.dispatcherUnblock)
	}
}
func (h *xargsHandoff) block(ctx context.Context, incoming <-chan xargsNext, done <-chan struct{}) (func(), error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if incoming != nil && (len(h.next) > 0 || h.closed || h.stopping()) {
		return func() {}, nil
	}
	select {
	case <-done:
		return func() {}, nil
	default:
	}
	unblock, err := h.activity.Block(ctx, commandprogram.WaitState{})
	if err != nil {
		return nil, err
	}
	h.dispatcherUnblock = unblock
	h.waitingInput = incoming != nil
	h.waitingChild = done
	return func() {
		h.mu.Lock()
		clearXargsWait(&h.dispatcherUnblock)
		h.waitingInput = false
		h.waitingChild = nil
		h.mu.Unlock()
	}, nil
}
