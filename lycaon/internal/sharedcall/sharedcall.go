// Package sharedcall runs one piece of work for several callers. The work lives
// until it finishes or its last caller leaves; one caller leaving never ends it
// for the others.
package sharedcall

import (
	"context"
	"errors"
	"sync"

	"github.com/lycaon/lycaon/internal/observability"
)

// ErrPanicked reports shared work that ended in a panic.
var ErrPanicked = errors.New("shared work ended unexpectedly")

// Call is one running or finished piece of shared work.
type Call[T any] struct {
	mu      sync.Mutex
	callers int

	cancel context.CancelFunc
	done   chan struct{}
	value  T
	err    error
}

// Start runs work with the values of ctx but not its cancellation. The caller
// counts as the first one and must call Wait.
func Start[T any](ctx context.Context, work func(context.Context) (T, error)) *Call[T] {
	shared, cancel := context.WithCancel(context.WithoutCancel(ctx)) // #nosec G118 -- Completion or the last caller to leave cancels it.
	c := &Call[T]{callers: 1, cancel: cancel, done: make(chan struct{})}
	go c.run(shared, work)
	return c
}

func (c *Call[T]) run(ctx context.Context, work func(context.Context) (T, error)) {
	defer close(c.done)
	defer c.cancel()
	defer func() {
		if recovered := recover(); recovered != nil {
			observability.LogRecoveredPanic("sharedcall", recovered)
			c.err = ErrPanicked
		}
	}()
	c.value, c.err = work(ctx)
}

// Join adds a caller, who must then call Wait. It reports false when every
// earlier caller has left, because the work is then ending without a result.
func (c *Call[T]) Join() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.callers == 0 {
		return false
	}
	c.callers++
	return true
}

// Wait returns the result, or the error of ctx when this caller leaves first.
// The last caller to leave stops the work and waits for it to end, so the work
// never outlives the calls it serves.
func (c *Call[T]) Wait(ctx context.Context) (T, error) {
	select {
	case <-c.done:
		return c.value, c.err
	case <-ctx.Done():
	}
	c.mu.Lock()
	c.callers--
	last := c.callers == 0
	c.mu.Unlock()
	if last {
		c.cancel()
		<-c.done
	}
	var zero T
	return zero, ctx.Err()
}
