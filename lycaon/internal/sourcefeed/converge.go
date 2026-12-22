package sourcefeed

import (
	"context"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/workcount"
)

const (
	externalChangeQuietWindow = 250 * time.Millisecond
	externalChangeMaxDelay    = 5 * time.Second
	// A held window keeps collecting past the maximum delay, up to this long.
	externalChangeHoldCeiling = 2 * time.Minute
)

type pendingExternalChange struct {
	root RootSpec
	rel  string
}

type pendingExternalBatch struct {
	changes []pendingExternalChange
	resync  bool
	// headMoved records that a git ref surface moved inside this window, so a
	// flush reconciles (and republishes git state) even with no file changes.
	headMoved bool
}

type convergerTimer interface {
	Stop() bool
}

// changeConverger batches path states until quiet or the maximum delay.
// Active holds extend the window up to holdCeiling.
type changeConverger struct {
	mu          sync.Mutex
	quiet       time.Duration
	maxDelay    time.Duration
	hold        func() bool
	holdCeiling time.Duration
	pending     map[string]pendingExternalChange
	first       time.Time
	timer       convergerTimer
	afterFunc   func(time.Duration, func()) convergerTimer
	generation  uint64
	overflow    bool
	headMoved   bool
	closed      bool
	flush       func(context.Context, pendingExternalBatch)
	onAdmit     *atomic.Uint64
	active      int
	idle        chan struct{}
	timers      int
	timersIdle  chan struct{}
}

func newChangeConverger(quiet, maxDelay time.Duration, flush func(context.Context, pendingExternalBatch)) *changeConverger {
	if quiet <= 0 {
		quiet = externalChangeQuietWindow
	}
	if maxDelay <= 0 {
		maxDelay = externalChangeMaxDelay
	}
	maxDelay = max(maxDelay, quiet)
	return &changeConverger{
		quiet: quiet, maxDelay: maxDelay, holdCeiling: externalChangeHoldCeiling,
		pending: make(map[string]pendingExternalChange), flush: flush,
	}
}

// holdWhile keeps a window open while the predicate holds, up to ceiling.
func (c *changeConverger) holdWhile(hold func() bool, ceiling time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hold = hold
	c.holdCeiling = max(ceiling, c.maxDelay)
}

func (c *changeConverger) setAdmitCounter(counter *atomic.Uint64) {
	c.mu.Lock()
	c.onAdmit = counter
	c.mu.Unlock()
}

func (c *changeConverger) busy() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.active > 0 || c.timers > 0
}

func (c *changeConverger) queue(ctx context.Context, root RootSpec, rel string) {
	if c == nil || rel == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	// Past the per-window cap the flush is one invalidation, so individual
	// paths stop being worth holding.
	if c.overflow {
		c.armLocked(ctx)
		return
	}
	key := root.ID + "\x00" + rel
	if _, exists := c.pending[key]; exists || len(c.pending) < maxChangesPerEvent {
		c.pending[key] = pendingExternalChange{root: root, rel: rel}
	} else {
		c.overflow = true
		clear(c.pending)
	}
	c.armLocked(ctx)
}

// queueHeadMoved schedules a flush for a git ref movement with no file paths,
// coalescing into the same window as any accompanying worktree changes so a
// checkout reconciles once, not twice.
func (c *changeConverger) queueHeadMoved(ctx context.Context) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.headMoved = true
	c.armLocked(ctx)
}

// queueResync records that the watcher could not identify every changed path.
// The next flush reconciles the source ledger and publishes a resync event.
func (c *changeConverger) queueResync(ctx context.Context) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.overflow = true
	c.armLocked(ctx)
}

func (c *changeConverger) armLocked(ctx context.Context) {
	now := time.Now()
	if c.first.IsZero() {
		c.first = now
		if c.active == 0 {
			c.idle = make(chan struct{})
		}
		c.active++
	}
	delay := c.quiet
	if remaining := c.maxDelay - now.Sub(c.first); remaining < delay {
		delay = remaining
	}
	if delay < 0 {
		delay = 0
	}
	c.generation++
	if c.onAdmit != nil {
		c.onAdmit.Add(1)
	}
	generation := c.generation
	flushCtx := context.WithoutCancel(ctx)
	c.scheduleTimerLocked(delay, flushCtx, generation)
}

func (c *changeConverger) scheduleTimerLocked(delay time.Duration, ctx context.Context, generation uint64) {
	c.stopTimerLocked()
	if c.timers == 0 {
		c.timersIdle = make(chan struct{})
	}
	c.timers++
	after := c.afterFunc
	if after == nil {
		after = func(d time.Duration, fn func()) convergerTimer {
			return time.AfterFunc(d, fn)
		}
	}
	c.timer = after(delay, func() {
		defer c.finishTimer()
		c.fire(ctx, generation)
	})
	if c.timer == nil {
		c.finishTimerLocked()
	}
}

func (c *changeConverger) stopTimerLocked() {
	if c.timer == nil {
		return
	}
	stopped := c.timer.Stop()
	c.timer = nil
	if stopped {
		c.finishTimerLocked()
	}
}

func (c *changeConverger) finishTimer() {
	c.mu.Lock()
	c.finishTimerLocked()
	c.mu.Unlock()
}

func (c *changeConverger) finishTimerLocked() {
	c.timers--
	if c.timers == 0 {
		close(c.timersIdle)
	}
}

func (c *changeConverger) fire(ctx context.Context, generation uint64) {
	c.mu.Lock()
	if c.closed || generation != c.generation {
		c.mu.Unlock()
		return
	}
	if c.hold != nil && time.Since(c.first) < c.holdCeiling && c.hold() {
		c.generation++
		next := c.generation
		c.scheduleTimerLocked(c.quiet, ctx, next)
		c.mu.Unlock()
		return
	}
	changes := c.takeLocked()
	c.mu.Unlock()
	defer c.finish()
	c.publish(ctx, changes)
}

// feedWork counts batched flushes of external changes and the paths they carried.
var feedWork = workcount.For("source_feed")

func (c *changeConverger) publish(ctx context.Context, changes pendingExternalBatch) {
	if (len(changes.changes) == 0 && !changes.resync && !changes.headMoved) || c.flush == nil {
		return
	}
	feedWork.Inc("change_flushes")
	feedWork.Add("changes_flushed", int64(len(changes.changes)))
	c.flush(ctx, changes)
}

func (c *changeConverger) close(ctx context.Context) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	c.generation++
	pending := !c.first.IsZero()
	changes := c.takeLocked()
	c.mu.Unlock()
	if pending {
		defer c.finish()
	}
	c.publish(ctx, changes)
}

// wait joins admitted batches and fired timer callbacks through completion.
func (c *changeConverger) wait(ctx context.Context) error {
	for {
		c.mu.Lock()
		active, idle := c.active, c.idle
		timers, timersIdle := c.timers, c.timersIdle
		c.mu.Unlock()
		var ch <-chan struct{}
		switch {
		case active > 0:
			ch = idle
		case timers > 0:
			ch = timersIdle
		default:
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// release drops closure references after close and wait have drained all work.
func (c *changeConverger) release() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed && c.active == 0 && c.timers == 0 {
		c.flush = nil
		c.hold = nil
		c.onAdmit = nil
		c.afterFunc = nil
	}
	c.mu.Unlock()
}

func (c *changeConverger) finish() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active--
	if c.active == 0 {
		close(c.idle)
	}
}

func (c *changeConverger) takeLocked() pendingExternalBatch {
	c.stopTimerLocked()
	out := make([]pendingExternalChange, 0, len(c.pending))
	for _, change := range c.pending {
		out = append(out, change)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].root.ID != out[j].root.ID {
			return out[i].root.ID < out[j].root.ID
		}
		return out[i].rel < out[j].rel
	})
	clear(c.pending)
	c.first = time.Time{}
	batch := pendingExternalBatch{changes: out, resync: c.overflow, headMoved: c.headMoved}
	c.overflow = false
	c.headMoved = false
	return batch
}
