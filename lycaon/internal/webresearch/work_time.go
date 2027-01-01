package webresearch

import (
	"context"
	"sync"
	"time"
)

// workTime is a context that ends after its time of work. The time stands
// still while other searches' requests hold back one of its own, so a search
// reads as much beside others as it does alone. Its parent's deadline stays.
type workTime struct {
	context.Context //nolint:containedctx // It is a context.

	mu      sync.Mutex
	done    chan struct{}
	err     error
	left    time.Duration
	running time.Time
	held    int
	timer   *time.Timer
}

type workTimeCtxKey struct{}

func withWorkTime(parent context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	w := &workTime{Context: parent, done: make(chan struct{}), left: limit, running: time.Now()}
	w.timer = time.AfterFunc(limit, func() { w.expire() })
	detach := context.AfterFunc(parent, func() { w.end(parent.Err()) })
	return w, func() {
		detach()
		w.end(context.Canceled)
	}
}

func (w *workTime) Done() <-chan struct{} { return w.done }

func (w *workTime) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

func (w *workTime) Value(key any) any {
	if key == (workTimeCtxKey{}) {
		return w
	}
	return w.Context.Value(key)
}

func (w *workTime) end(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.endLocked(err)
}

func (w *workTime) endLocked(err error) {
	if w.err != nil {
		return
	}
	w.err = err
	w.timer.Stop()
	close(w.done)
}

// expire ends the context unless the time was held or extended since the timer
// was set.
func (w *workTime) expire() {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch left := w.remainingLocked(); {
	case w.held > 0 || w.err != nil:
	case left > 0:
		w.timer.Reset(left)
	default:
		w.endLocked(context.DeadlineExceeded)
	}
}

func (w *workTime) remainingLocked() time.Duration {
	if w.held > 0 {
		return w.left
	}
	return w.left - time.Since(w.running)
}

// hold stops the time until the returned function runs.
func (w *workTime) hold() func() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.held == 0 {
		w.left = w.remainingLocked()
		w.timer.Stop()
	}
	w.held++
	return sync.OnceFunc(func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.held--
		if w.held == 0 && w.err == nil {
			w.running = time.Now()
			w.timer.Reset(w.left)
		}
	})
}

func workTimeFrom(ctx context.Context) *workTime {
	w, _ := ctx.Value(workTimeCtxKey{}).(*workTime)
	return w
}

// workLeft is the time that ctx leaves for work from now on.
func workLeft(ctx context.Context) (time.Duration, bool) {
	deadline, bounded := ctx.Deadline()
	left := time.Until(deadline)
	w := workTimeFrom(ctx)
	if w == nil {
		return left, bounded
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if own := w.remainingLocked(); !bounded || own < left {
		left = own
	}
	return left, true
}
