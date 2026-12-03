package hostpower

import (
	"context"
	"errors"
	"time"
)

// Each demand outlives duplicate and overlapping events. Its context is canceled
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
	check := c.check
	c.check = false
	return demand{
		ctx: c.ctx, check: check,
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
		var held Lease
		var failure error
		if next.check {
			held, failure = c.checkAndAcquire(next)
		}
		var provider string
		if held != nil {
			provider = held.Provider()
		} else {
			failure = errors.Join(releaseErr, failure)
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

func (c *Controller) checkAndAcquire(next demand) (Lease, error) {
	if !c.available(next) || !next.want {
		return nil, nil
	}
	held, err := c.inhibitor.Acquire(next.ctx)
	if held == nil && err == nil {
		err = errors.New("idle-sleep assertion was not acquired")
	}
	return held, err
}

func (c *Controller) retire(next demand, held Lease, current bool) error {
	var ended error
	var lost bool
	if current {
		ended, lost = c.wait(next, held)
	}
	if held == nil {
		return nil
	}
	releaseErr := held.Release()
	if lost {
		if ended == nil {
			ended = releaseErr
		}
		if ended == nil {
			ended = errors.New("idle-sleep assertion exited unexpectedly")
		}
		c.mu.Lock()
		c.finishLocked("", ended)
		c.mu.Unlock()
		_, _ = c.wait(next, nil)
	}
	return releaseErr
}

// wait serves Settings reads without disturbing a lease or postponing a retry.
func (c *Controller) wait(next demand, held Lease) (error, bool) {
	var ended <-chan error
	var retry <-chan time.Time
	if held != nil {
		ended = held.Done()
	} else if next.want {
		retry = time.After(c.retryDelay)
	}
	for {
		select {
		case <-next.ctx.Done():
			return nil, false
		case err := <-ended:
			return err, true
		case <-retry:
			c.mu.Lock()
			if next.ctx == c.ctx {
				c.requestLocked(true)
			}
			c.mu.Unlock()
			return nil, false
		case reply := <-c.snapshots:
			c.replySnapshot(next, held, reply)
		}
	}
}

func (c *Controller) replySnapshot(next demand, held Lease, reply chan<- Status) {
	defer close(reply)
	if held == nil && next.ctx.Err() == nil {
		c.available(next)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx == next.ctx {
		reply <- c.statusLocked()
	}
}

func (c *Controller) finishLocked(provider string, err error) {
	c.provider = provider
	c.lastError = errorText(err)
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
