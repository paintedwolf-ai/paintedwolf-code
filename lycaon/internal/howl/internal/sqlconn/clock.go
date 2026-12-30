package sqlconn

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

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
// preparation runs and resuming with the remaining budget afterward. It
// implements context.Context so an expired own-time limit reports
// context.DeadlineExceeded while caller cancellation reports parent.Err().
type statementClock struct {
	parent     context.Context
	clk        meterClock
	limit      time.Duration
	done       chan struct{}
	stopParent func() bool

	mu           sync.Mutex
	err          error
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
	sc := &statementClock{
		parent:    parent,
		clk:       clk,
		limit:     limit,
		done:      make(chan struct{}),
		remaining: limit,
	}
	if err := parent.Err(); err != nil {
		sc.finish(err, false)
	} else {
		sc.stopParent = context.AfterFunc(parent, sc.onParentDone)
		sc.mu.Lock()
		sc.startLocked()
		sc.mu.Unlock()
	}
	return relation.WithPreparation(sc, sc.runPreparation), sc
}

func (sc *statementClock) Deadline() (time.Time, bool) { return sc.parent.Deadline() }

func (sc *statementClock) Done() <-chan struct{} { return sc.done }

func (sc *statementClock) Err() error {
	sc.mu.Lock()
	err := sc.err
	sc.mu.Unlock()
	return err
}

func (sc *statementClock) Value(key any) any { return sc.parent.Value(key) }

func (sc *statementClock) timedOut() bool { return sc.expired.Load() }

func (sc *statementClock) onParentDone() {
	err := sc.parent.Err()
	if err == nil {
		err = context.Canceled
	}
	sc.finish(err, false)
}

func (sc *statementClock) finish(cause error, expired bool) {
	sc.mu.Lock()
	if sc.err != nil {
		sc.mu.Unlock()
		return
	}
	sc.err = cause
	if expired {
		sc.remaining = 0
		sc.expired.Store(true)
	}
	sc.timerGen++
	t := sc.timer
	sc.timer = nil
	close(sc.done)
	sc.mu.Unlock()
	if t != nil {
		t.Stop()
	}
}

func (sc *statementClock) stop() {
	if sc.stopParent != nil {
		sc.stopParent()
	}
	sc.mu.Lock()
	sc.stopped = true
	sc.timerGen++
	t := sc.timer
	sc.timer = nil
	if sc.err == nil {
		sc.err = context.Canceled
		close(sc.done)
	}
	sc.mu.Unlock()
	if t != nil {
		t.Stop()
	}
}

func (sc *statementClock) startLocked() {
	if sc.stopped || sc.paused > 0 || sc.err != nil {
		return
	}
	if sc.remaining <= 0 {
		sc.err = context.DeadlineExceeded
		sc.remaining = 0
		sc.expired.Store(true)
		close(sc.done)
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
	if sc.stopped || sc.paused > 0 || sc.timerGen != gen || sc.err != nil {
		sc.mu.Unlock()
		return
	}
	sc.timer = nil
	sc.remaining = 0
	sc.err = context.DeadlineExceeded
	sc.expired.Store(true)
	close(sc.done)
	sc.mu.Unlock()
}

func (sc *statementClock) runPreparation(ctx context.Context, fn func(context.Context) error) error {
	sc.mu.Lock()
	if sc.stopped || sc.err != nil {
		err := sc.err
		sc.mu.Unlock()
		return err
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
			sc.err = context.DeadlineExceeded
			sc.expired.Store(true)
			close(sc.done)
			sc.mu.Unlock()
			return context.DeadlineExceeded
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
