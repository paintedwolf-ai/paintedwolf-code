package hostpower

import (
	"context"
	"errors"
	"time"
)

// Each demand outlives duplicate and overlapping events. Its channel closes
// when settings, the first or last work edge, or a retry invalidates it.
type demand struct {
	ctx    context.Context
	check  bool
	want   bool
	closed bool
}

func (c *Controller) demand() demand {
	c.mu.Lock()
	defer c.mu.Unlock()
	return demand{
		ctx: c.ctx, check: c.check,
		want: c.enabled && len(c.active) > 0 && !c.closed, closed: c.closed,
	}
}

// Only this worker calls the platform. It retires each lease before acting on
// new demand, including one acquired while the previous demand was ending.
func (c *Controller) run() {
	defer close(c.done)
	var releaseErr error
	for {
		next := c.demand()
		if next.closed {
			c.mu.Lock()
			c.closeErr = releaseErr
			c.finishLocked("", releaseErr)
			c.mu.Unlock()
			return
		}
		var held lease
		var failure error
		if next.check {
			held, failure = c.checkAndAcquire(next)
		}
		failure = errors.Join(releaseErr, failure)
		var provider string
		if held != nil {
			provider = held.Provider()
		}
		c.mu.Lock()
		current := next.ctx == c.ctx
		if current {
			c.finishLocked(provider, failure)
		}
		c.mu.Unlock()
		releaseErr = c.retire(next, held, current)
	}
}

// available records the platform's answer for Settings only while the probe
// still belongs to current demand. Acquisition failures have their own status.
func (c *Controller) available(next demand) bool {
	var unavailable error
	if c.inhibitor == nil {
		unavailable = &UnavailableError{}
	} else {
		unavailable = c.inhibitor.Availability(next.ctx)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if next.ctx != c.ctx {
		return false
	}
	c.known = true
	c.unavailable = errorText(unavailable)
	return unavailable == nil
}

func (c *Controller) checkAndAcquire(next demand) (lease, error) {
	if !c.available(next) || !next.want {
		return nil, nil
	}
	held, err := c.inhibitor.Acquire(next.ctx)
	if held == nil && err == nil {
		err = errors.New("idle-sleep assertion was not acquired")
	}
	return held, err
}

func (c *Controller) retire(next demand, held lease, current bool) error {
	if held == nil {
		if current {
			c.awaitRetry(next)
		}
		return nil
	}
	if !current {
		return held.Release()
	}
	select {
	case <-next.ctx.Done():
		return held.Release()
	case err := <-held.Done():
		releaseErr := held.Release()
		if err == nil {
			err = releaseErr
		}
		if err == nil {
			err = errors.New("idle-sleep assertion exited unexpectedly")
		}
		c.mu.Lock()
		c.provider = ""
		c.lastError = err.Error()
		c.mu.Unlock()
		c.awaitRetry(next)
		return releaseErr
	}
}

func (c *Controller) awaitRetry(next demand) {
	if !next.want {
		<-next.ctx.Done()
		return
	}
	select {
	case <-next.ctx.Done():
	case <-time.After(c.retryDelay):
		c.mu.Lock()
		if next.ctx == c.ctx {
			c.requestLocked(true)
		}
		c.mu.Unlock()
	}
}

func (c *Controller) finishLocked(provider string, err error) {
	c.pending = false
	c.provider = provider
	c.lastError = errorText(err)
	c.settled.Broadcast()
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
