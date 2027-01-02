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
	// refsChanged records that a tag or a remote branch changed. Git state is
	// published again; the files need no reconciling.
	refsChanged bool
}

func (b pendingExternalBatch) empty() bool {
	return len(b.changes) == 0 && !b.resync && !b.headMoved && !b.refsChanged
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
	timer       *time.Timer
	generation  uint64
	overflow    bool
	headMoved   bool
	refsChanged bool
	closed      bool
	flush       func(context.Context, pendingExternalBatch)
	onAdmit     *atomic.Uint64
	active      int
	idle        chan struct{}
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
	return c.active > 0
}

func (c *changeConverger) queue(ctx context.Context, root RootSpec, rel string) bool {
	if c == nil || rel == "" {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	// Past the per-window cap the flush is one invalidation, so individual
	// paths stop being worth holding.
	if c.overflow {
		c.armLocked(ctx)
		return true
	}
	key := root.ID + "\x00" + rel
	if _, exists := c.pending[key]; exists || len(c.pending) < maxChangesPerEvent {
		c.pending[key] = pendingExternalChange{root: root, rel: rel}
	} else {
		c.overflow = true
		clear(c.pending)
	}
	c.armLocked(ctx)
	return true
}

// queueRefsChanged schedules a flush for a ref that moved while the checkout stayed.
func (c *changeConverger) queueRefsChanged(ctx context.Context) bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	c.refsChanged = true
	c.armLocked(ctx)
	return true
}

// queueHeadMoved schedules a flush for a git ref movement with no file paths,
// coalescing into the same window as any accompanying worktree changes so a
// checkout reconciles once, not twice.
func (c *changeConverger) queueHeadMoved(ctx context.Context) bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	c.headMoved = true
	c.armLocked(ctx)
	return true
}

// queueResync records that the watcher could not identify every changed path.
// The next flush reconciles the source ledger and publishes a resync event.
func (c *changeConverger) queueResync(ctx context.Context) bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	c.overflow = true
	c.armLocked(ctx)
	return true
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
	if c.timer != nil {
		c.timer.Stop()
	}
	c.generation++
	if c.onAdmit != nil {
		c.onAdmit.Add(1)
	}
	generation := c.generation
	flushCtx := context.WithoutCancel(ctx)
	c.timer = time.AfterFunc(delay, func() { c.fire(flushCtx, generation) })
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
		c.timer = time.AfterFunc(c.quiet, func() { c.fire(ctx, next) })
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
	if changes.empty() || c.flush == nil {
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

// closeWithoutFlush seals the converger without invoking flush and returns any
// waiting batch along with the time of its first change.
func (c *changeConverger) closeWithoutFlush() (pendingExternalBatch, time.Time) {
	if c == nil {
		return pendingExternalBatch{}, time.Time{}
	}
	c.mu.Lock()
	c.closed = true
	c.generation++
	first := c.first
	changes := c.takeLocked()
	if !first.IsZero() {
		c.active--
		if c.active == 0 {
			close(c.idle)
		}
	}
	c.mu.Unlock()
	return changes, first
}

// absorb merges a waiting batch transferred from a replaced converger while
// preserving the earliest first-change time so maxDelay does not restart.
func (c *changeConverger) absorb(ctx context.Context, batch pendingExternalBatch, first time.Time) {
	if c == nil || (len(batch.changes) == 0 && !batch.resync && !batch.headMoved) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if batch.resync {
		c.overflow = true
		clear(c.pending)
	}
	if batch.headMoved {
		c.headMoved = true
	}
	if !c.overflow {
		for _, change := range batch.changes {
			if change.rel == "" {
				continue
			}
			key := change.root.ID + "\x00" + change.rel
			if _, exists := c.pending[key]; exists || len(c.pending) < maxChangesPerEvent {
				c.pending[key] = change
			} else {
				c.overflow = true
				clear(c.pending)
				break
			}
		}
	}
	if !first.IsZero() {
		if c.first.IsZero() {
			c.first = first
			if c.active == 0 {
				c.idle = make(chan struct{})
			}
			c.active++
		} else if first.Before(c.first) {
			c.first = first
		}
	}
	c.armLocked(ctx)
}

// wait joins admitted batches through their synchronous publication.
func (c *changeConverger) wait(ctx context.Context) error {
	for {
		c.mu.Lock()
		active, idle := c.active, c.idle
		c.mu.Unlock()
		if active == 0 {
			return nil
		}
		select {
		case <-idle:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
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
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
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
	batch := pendingExternalBatch{changes: out, resync: c.overflow, headMoved: c.headMoved, refsChanged: c.refsChanged}
	c.overflow = false
	c.headMoved = false
	c.refsChanged = false
	return batch
}
