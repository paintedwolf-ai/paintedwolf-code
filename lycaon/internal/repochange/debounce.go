package repochange

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// DefaultDebounce is the coalesce window for WorktreeChanged bursts.
const DefaultDebounce = 75 * time.Millisecond

// debouncer coalesces WorktreeChanged Notify calls per project dir.
type debouncer struct {
	delay time.Duration

	mu      sync.Mutex
	pending map[string]*debounceEntry
	active  map[*debounceEntry]struct{}
	closed  bool
	// retiredWriteReported records the first change posted after retirement.
	retiredWriteReported bool
	// schedule arms delayed delivery for a pending burst; nil uses time.AfterFunc.
	schedule func(time.Duration, func()) *time.Timer
}

type debounceEntry struct {
	ctx        context.Context
	timer      *time.Timer
	root       string
	projectDir string
	done       chan struct{}
	changes    map[string]WorktreeChangeKind
	source     Source
	firstEpoch Epoch
	epochGap   bool
	epoch      Epoch
	// A resync covers the changes accepted up to resyncEpoch; later changes
	// stay paths so observers can apply them after the resync.
	resyncEpoch Epoch
	after       map[string]WorktreeChangeKind
	afterGap    bool
}

// newDebouncer returns a coalescing Notify helper. delay ≤ 0 uses DefaultDebounce.
func newDebouncer(delay time.Duration) *debouncer {
	if delay <= 0 {
		delay = DefaultDebounce
	}
	return &debouncer{delay: delay, pending: map[string]*debounceEntry{}, active: map[*debounceEntry]struct{}{}}
}

func (d *debouncer) currentDelay() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.delay
}

// UseDebounce flushes pending changes before swapping the process coalesce window.
func UseDebounce(ctx context.Context, delay time.Duration) (restore func()) {
	flushCtx := context.WithoutCancel(ctx)
	set := func(next time.Duration) {
		d := processWatchers().debounce
		d.flush(flushCtx)
		d.mu.Lock()
		d.delay = next
		d.mu.Unlock()
	}
	previous := processWatchers().debounce.currentDelay()
	set(delay)
	return func() { set(previous) }
}

// flushPasses bounds work from continuous producers.
const flushPasses = 8

func (d *debouncer) flush(ctx context.Context) {
	if d == nil {
		return
	}
	for range flushPasses {
		d.mu.Lock()
		keys := make([]string, 0, len(d.pending))
		for k, ent := range d.pending {
			if ent.timer != nil {
				ent.timer.Stop()
			}
			keys = append(keys, k)
		}
		d.mu.Unlock()
		if len(keys) == 0 {
			return
		}
		for _, k := range keys {
			d.mu.Lock()
			ent := d.pending[k]
			d.mu.Unlock()
			if ent != nil {
				d.deliver(ctx, k, ent)
			}
		}
	}
}

// NotifyWorktreeDebounced merges paths for dir and fires one WorktreeChanged after delay.
func NotifyWorktreeDebounced(ctx context.Context, dir string, paths []string, source Source) {
	processWatchers().debounce.NotifyWorktree(ctx, dir, paths, source)
}

// NotifyWorktreeChangesDebounced merges structured path changes for dir and fires one WorktreeChanged after delay.
func NotifyWorktreeChangesDebounced(ctx context.Context, dir string, changes []WorktreeChange, source Source) {
	processWatchers().debounce.NotifyWorktreeChanges(ctx, dir, changes, source)
}

// NotifyWorktree schedules a coalesced WorktreeChanged for dir.
func (d *debouncer) NotifyWorktree(ctx context.Context, dir string, paths []string, source Source) {
	changes := make([]WorktreeChange, 0, len(paths))
	for _, path := range paths {
		changes = append(changes, WorktreeChange{Path: path, Kind: WorktreeChangeUnknown})
	}
	d.NotifyWorktreeChanges(ctx, dir, changes, source)
}

// RetiredWatcherRefusal is the reason attribute logged when a worktree change
// arrives after the watcher lifetime retired.
const RetiredWatcherRefusal = "watcher_lifetime_retired"

// refuseAfterRetirement reports the first change posted after the watcher
// lifetime retired. Retirement seals admission: a producer still posting is
// released after its dependency, which the resource order should prevent.
func refuseAfterRetirement(ctx context.Context, projectDir string) {
	slog.WarnContext(ctx, "worktree change refused after watcher retirement",
		"root", projectDir, "reason", RetiredWatcherRefusal)
}

// NotifyWorktreeChanges schedules a coalesced WorktreeChanged with structured path facts.
func (d *debouncer) NotifyWorktreeChanges(ctx context.Context, dir string, changes []WorktreeChange, source Source) <-chan struct{} {
	if d == nil {
		Notify(ctx, Event{ProjectDir: dir, Kind: WorktreeChanged, Changes: changes, Source: source})
		return nil
	}
	key := rootKey(dir)
	if key == "" {
		return nil
	}
	projectDir := absClean(dir)
	if source == "" {
		source = SourceMutation
	}
	normalized := normalizeDebouncedChanges(projectDir, key, changes, source)
	if len(normalized) == 0 {
		return nil
	}
	d.mu.Lock()
	if d.closed {
		report := !d.retiredWriteReported
		d.retiredWriteReported = true
		d.mu.Unlock()
		if report {
			refuseAfterRetirement(ctx, projectDir)
		}
		return nil
	}
	defer d.mu.Unlock()
	ent := d.pending[key]
	if ent == nil {
		done := make(chan struct{})
		first := beginPublication(key, done)
		// Preserve context values after the mutating call returns.
		flushCtx := context.WithoutCancel(ctx)
		ent = &debounceEntry{ctx: flushCtx, root: key, projectDir: projectDir, done: done, changes: map[string]WorktreeChangeKind{}, source: source, firstEpoch: first, epoch: first}
		d.pending[key] = ent
		d.active[ent] = struct{}{}
		deliverFn := func() {
			d.deliver(ent.ctx, key, ent)
		}
		if d.schedule != nil {
			ent.timer = d.schedule(d.delay, deliverFn)
		} else {
			ent.timer = time.AfterFunc(d.delay, deliverFn)
		}
	}
	if ent != nil && len(ent.changes) > 0 {
		epoch := Advance(key)
		gap := epoch.Value != ent.epoch.Value+1
		if ent.resyncEpoch.Value != 0 {
			ent.afterGap = ent.afterGap || gap
		} else {
			ent.epochGap = ent.epochGap || gap
		}
		ent.epoch = epoch
	}
	// Prefer mutation over watcher when a burst mixes sources.
	if source == SourceMutation || ent.source == "" {
		ent.source = source
	}
	for _, change := range normalized {
		path := change.Path
		pending := ent.changes
		if ent.resyncEpoch.Value != 0 {
			if ent.after == nil {
				ent.after = map[string]WorktreeChangeKind{}
			}
			pending = ent.after
		}
		if (path == "." && change.Kind == WorktreeChangeResync) || len(pending) >= maxDebouncePaths {
			// A burst wider than any consumer reconciles path by path is the
			// whole tree; naming the root says so in one entry.
			clear(ent.changes)
			ent.changes["."] = WorktreeChangeResync
			ent.epochGap = ent.epochGap || ent.afterGap
			ent.resyncEpoch, ent.after, ent.afterGap = ent.epoch, nil, false
			return ent.done
		}
		if previous, found := pending[path]; found {
			pending[path] = mergeWorktreeChangeKind(previous, change.Kind)
		} else {
			pending[path] = change.Kind
		}
	}
	return ent.done
}

// maxDebouncePaths bounds one flush. Past it the flush names the root, which
// every consumer reads as a whole-tree change.
const maxDebouncePaths = 65536

func debounceDeliveryDir(root, projectDir string) string {
	if root == "" || projectDir == root {
		return projectDir
	}
	if rootKey(projectDir) == root {
		return projectDir
	}
	return root
}

func (d *debouncer) deliver(ctx context.Context, key string, ent *debounceEntry) {
	d.mu.Lock()
	if d.pending[key] != ent {
		d.mu.Unlock()
		return
	}
	delete(d.pending, key)
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.active, ent)
		finishPublication(key, ent.firstEpoch, ent.done)
		d.mu.Unlock()
	}()
	first := ent.firstEpoch.Value
	last := ent.epoch
	gap := ent.epochGap
	if len(ent.after) > 0 {
		last = ent.resyncEpoch
	} else {
		gap = gap || ent.afterGap
	}
	if gap {
		// The burst cannot attest to intervening generations it did not accept.
		first = last.Value
	}
	Notify(ctx, Event{
		ProjectDir: debounceDeliveryDir(ent.root, ent.projectDir), Kind: WorktreeChanged, Changes: worktreeChanges(ent.changes),
		Source: ent.source, FirstWorktreeEpoch: first,
		WorktreeEpoch: last.Value, EpochBootID: last.BootID,
	})
	if len(ent.after) == 0 {
		return
	}
	first = ent.resyncEpoch.Value + 1
	if ent.afterGap {
		first = ent.epoch.Value
	}
	// Revalidate deliveryDir after the first Notify callback in case an observer
	// retargeted or removed the alias during the resync delivery.
	Notify(ctx, Event{
		ProjectDir: debounceDeliveryDir(ent.root, ent.projectDir), Kind: WorktreeChanged, Changes: worktreeChanges(ent.after),
		Source: ent.source, FirstWorktreeEpoch: first,
		WorktreeEpoch: ent.epoch.Value, EpochBootID: ent.epoch.BootID,
	})
}

func worktreeChanges(byPath map[string]WorktreeChangeKind) []WorktreeChange {
	changes := make([]WorktreeChange, 0, len(byPath))
	for path, kind := range byPath {
		changes = append(changes, WorktreeChange{Path: path, Kind: kind})
	}
	return changes
}

// expedite starts any pending burst for dir on its own goroutine and returns
// the completion channels of every pending or running delivery for dir.
func (d *debouncer) expedite(dir string) []<-chan struct{} {
	if d == nil {
		return nil
	}
	key := rootKey(dir)
	if key == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var pending []<-chan struct{}
	for ent := range d.active {
		if ent.root != key {
			continue
		}
		pending = append(pending, ent.done)
		if ent.timer != nil && ent.timer.Stop() {
			go d.deliver(ent.ctx, ent.root, ent)
		}
	}
	return pending
}

// retire seals new bursts and settles every accepted delivery.
func (d *debouncer) retire(ctx context.Context) error {
	d.mu.Lock()
	d.closed = true
	entries := make([]*debounceEntry, 0, len(d.active))
	for ent := range d.active {
		entries = append(entries, ent)
		if ent.timer != nil && ent.timer.Stop() {
			go d.deliver(context.WithoutCancel(ctx), ent.root, ent)
		}
	}
	d.mu.Unlock()
	for _, ent := range entries {
		select {
		case <-ent.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
