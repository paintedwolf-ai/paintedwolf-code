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

// statementClock meters a statement's own execution time and shared
// preparation time under separate budgets. It uses context.WithCancelCause so
// parent cancellation propagates synchronously to derived contexts and budget
// expiry records hardening.Limit as the cause.
type statementClock struct {
	clk       meterClock
	limit     time.Duration
	prepLimit time.Duration
	limited   context.Context
	cancel    context.CancelCauseFunc

	mu            sync.Mutex
	remaining     time.Duration
	runningSince  time.Time
	prepRemaining time.Duration
	prepSince     time.Time
	paused        int
	timer         clockTimer
	timerGen      uint64
	prepTimer     clockTimer
	prepTimerGen  uint64
	stopped       bool
	expiredLim    atomic.Pointer[hardening.Limit]
}

type statementClockContext struct {
	context.Context
	sc *statementClock
}

func (c statementClockContext) Err() error {
	if c.sc.timedOut() {
		return context.DeadlineExceeded
	}
	return c.Context.Err()
}

func newStatementClock(parent context.Context, limit time.Duration, clk meterClock) (context.Context, *statementClock) {
	if clk == nil {
		clk = realClock{}
	}
	limited, cancel := context.WithCancelCause(parent)
	sc := &statementClock{
		clk:           clk,
		limit:         limit,
		prepLimit:     PreparationDeadline,
		cancel:        cancel,
		remaining:     limit,
		prepRemaining: PreparationDeadline,
	}
	wrapped := relation.WithPreparation(statementClockContext{Context: limited, sc: sc}, sc.runPreparation)
	sc.limited = wrapped
	sc.mu.Lock()
	sc.startLocked()
	sc.mu.Unlock()
	return wrapped, sc
}

func (sc *statementClock) timedOut() bool                 { return sc.expiredLim.Load() != nil }
func (sc *statementClock) expiredLimit() *hardening.Limit { return sc.expiredLim.Load() }

func (sc *statementClock) stop() {
	sc.mu.Lock()
	sc.stopped = true
	sc.timerGen++
	sc.prepTimerGen++
	t := sc.timer
	sc.timer = nil
	pt := sc.prepTimer
	sc.prepTimer = nil
	sc.mu.Unlock()
	if t != nil {
		t.Stop()
	}
	if pt != nil {
		pt.Stop()
	}
	sc.cancel(nil)
}

func (sc *statementClock) startLocked() {
	if sc.stopped || sc.paused > 0 || sc.limited.Err() != nil {
		return
	}
	if sc.remaining <= 0 {
		lim := &hardening.Limit{Time: sc.limit}
		sc.expiredLim.Store(lim)
		sc.cancel(lim)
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
	lim := &hardening.Limit{Time: sc.limit}
	sc.expiredLim.Store(lim)
	sc.mu.Unlock()
	sc.cancel(lim)
}

func (sc *statementClock) onPrepExpire(gen uint64) {
	sc.mu.Lock()
	if sc.stopped || sc.paused == 0 || sc.prepTimerGen != gen {
		sc.mu.Unlock()
		return
	}
	sc.prepTimer = nil
	sc.prepRemaining = 0
	lim := &hardening.Limit{Time: sc.prepLimit}
	sc.expiredLim.Store(lim)
	sc.mu.Unlock()
	sc.cancel(lim)
}

func (sc *statementClock) runPreparation(ctx context.Context, fn func(context.Context) error) error {
	sc.mu.Lock()
	if sc.stopped || sc.limited.Err() != nil {
		sc.mu.Unlock()
		if err := sc.limited.Err(); err != nil {
			return err
		}
		return context.Canceled
	}
	if sc.paused == 0 {
		now := sc.clk.now()
		elapsed := now.Sub(sc.runningSince)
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
			lim := &hardening.Limit{Time: sc.limit}
			sc.expiredLim.Store(lim)
			sc.mu.Unlock()
			sc.cancel(lim)
			return sc.limited.Err()
		}
		if sc.prepRemaining <= 0 {
			sc.prepRemaining = 0
			lim := &hardening.Limit{Time: sc.prepLimit}
			sc.expiredLim.Store(lim)
			sc.mu.Unlock()
			sc.cancel(lim)
			return sc.limited.Err()
		}
		sc.prepSince = now
		sc.prepTimerGen++
		gen := sc.prepTimerGen
		sc.prepTimer = sc.clk.afterFunc(sc.prepRemaining, func() {
			sc.onPrepExpire(gen)
		})
	}
	sc.paused++
	sc.mu.Unlock()

	defer func() {
		sc.mu.Lock()
		sc.paused--
		if sc.paused == 0 {
			elapsed := sc.clk.now().Sub(sc.prepSince)
			if elapsed > 0 {
				sc.prepRemaining -= elapsed
				if sc.prepRemaining < 0 {
					sc.prepRemaining = 0
				}
			}
			sc.prepTimerGen++
			pt := sc.prepTimer
			sc.prepTimer = nil
			if pt != nil {
				pt.Stop()
			}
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
