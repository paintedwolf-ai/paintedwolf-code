package sqlconn

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

type clockTimer interface {
	Stop() bool
}

type meterClock interface {
	now() time.Time
	afterFunc(d time.Duration, f func()) clockTimer
}

type realClock struct{}

func (realClock) now() time.Time                                 { return time.Now() }
func (realClock) afterFunc(d time.Duration, f func()) clockTimer { return time.AfterFunc(d, f) }

// statementClock meters a statement's own execution time, pausing while shared
// preparation runs and resuming with the remaining budget afterward. It uses
// context.WithCancelCause so parent cancellation propagates synchronously to
// derived contexts and own-time expiry records hardening.Limit as the cause.
type statementClock struct {
	clk     meterClock
	limit   time.Duration
	limited context.Context
	cancel  context.CancelCauseFunc

	mu           sync.Mutex
	remaining    time.Duration
	runningSince time.Time
	paused       int
	timer        clockTimer
	timerGen     uint64
	stopped      bool
	expired      atomic.Bool
}

func newStatementClock(parent context.Context, limit time.Duration, clk meterClock) (context.Context, *statementClock) {
	if clk == nil {
		clk = realClock{}
	}
	limited, cancel := context.WithCancelCause(parent)
	sc := &statementClock{
		clk:       clk,
		limit:     limit,
		cancel:    cancel,
		remaining: limit,
	}
	limited = statementClockContext{Context: limited, parent: parent, sc: sc}
	limited = relation.WithPreparation(limited, sc.runPreparation)
	sc.limited = limited
	sc.mu.Lock()
	sc.startLocked()
	sc.mu.Unlock()
	return limited, sc
}

func (sc *statementClock) timedOut() bool { return sc.expired.Load() }

func (sc *statementClock) stop() {
	sc.mu.Lock()
	sc.stopped = true
	sc.timerGen++
	t := sc.timer
	sc.timer = nil
	sc.mu.Unlock()
	if t != nil {
		t.Stop()
	}
	sc.cancel(nil)
}

func (sc *statementClock) startLocked() {
	if sc.stopped || sc.paused > 0 || sc.limited.Err() != nil {
		return
	}
	if sc.remaining <= 0 {
		sc.expired.Store(true)
		sc.cancel(&hardening.Limit{Time: sc.limit})
		return
	}
	sc.runningSince = sc.clk.now()
	sc.timerGen++
	gen := sc.timerGen
	sc.timer = sc.clk.afterFunc(sc.remaining, func() {
		sc.onExpire(gen)
	})
}

func (sc *statementClock) onExpire(gen uint64) {
	sc.mu.Lock()
	if sc.stopped || sc.paused > 0 || sc.timerGen != gen {
		sc.mu.Unlock()
		return
	}
	sc.timer = nil
	sc.remaining = 0
	sc.expired.Store(true)
	sc.mu.Unlock()
	sc.cancel(&hardening.Limit{Time: sc.limit})
}

func (sc *statementClock) runPreparation(ctx context.Context, fn func(context.Context) error) error {
	sc.mu.Lock()
	if sc.stopped || sc.limited.Err() != nil {
		sc.mu.Unlock()
		return sc.limited.Err()
	}
	if sc.paused == 0 {
		elapsed := sc.clk.now().Sub(sc.runningSince)
		if elapsed > 0 {
			sc.remaining -= elapsed
		}
		sc.timerGen++
		t := sc.timer
		sc.timer = nil
		if t != nil {
			t.Stop()
		}
		if sc.remaining <= 0 {
			sc.remaining = 0
			sc.expired.Store(true)
			sc.mu.Unlock()
			sc.cancel(&hardening.Limit{Time: sc.limit})
			return sc.limited.Err()
		}
	}
	sc.paused++
	sc.mu.Unlock()

	defer func() {
		sc.mu.Lock()
		sc.paused--
		if sc.paused == 0 {
			sc.startLocked()
		}
		sc.mu.Unlock()
	}()

	return fn(ctx)
}

type statementClockContext struct {
	context.Context
	parent context.Context
	sc     *statementClock
}

func (c statementClockContext) Err() error {
	if err := c.parent.Err(); err != nil {
		return err
	}
	if c.sc.expired.Load() {
		return context.DeadlineExceeded
	}
	return c.Context.Err()
}
