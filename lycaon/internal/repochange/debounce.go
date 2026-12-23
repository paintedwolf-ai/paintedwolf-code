package repochange

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/observability"
)

// DefaultDebounce is the coalesce window for WorktreeChanged bursts.
const DefaultDebounce = 75 * time.Millisecond

// debouncer coalesces WorktreeChanged Notify calls per project dir.
type debouncer struct {
	delay    time.Duration
	maxPaths int
	// bus is the stream whose generations and observers this debouncer feeds.
	bus *eventBus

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
	changes    map[reportedPath]WorktreeChangeKind
	cause      ProducerCause
	collapsed  bool
	opening    OpeningProvenance
	firstEpoch Epoch
	epochGap   bool
	epoch      Epoch
	// A resync covers the changes accepted up to resyncEpoch; later changes
	// stay paths so observers can apply them after the resync.
	resyncEpoch Epoch
	after       map[reportedPath]WorktreeChangeKind
	afterCause  ProducerCause
	afterGap    bool
}

// newDebouncer returns a coalescing Notify helper. delay ≤ 0 uses DefaultDebounce.
func newDebouncer(delay time.Duration) *debouncer {
	return newStreamDebouncer(delay, sharedBus)
}

func newStreamDebouncer(delay time.Duration, bus *eventBus) *debouncer {
	if delay <= 0 {
		delay = DefaultDebounce
	}
	return &debouncer{delay: delay, bus: bus, pending: map[string]*debounceEntry{}, active: map[*debounceEntry]struct{}{}}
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
		reg := processWatchers()
		for _, d := range []*debouncer{reg.debounce, reg.credDebounce} {
			if d == nil {
				continue
			}
			d.flush(flushCtx)
			d.mu.Lock()
			d.delay = next
			d.mu.Unlock()
		}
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

// NotifyWorktreeChangesDebouncedWithCause merges structured path changes with an explicit diagnostic cause.
func NotifyWorktreeChangesDebouncedWithCause(ctx context.Context, dir string, changes []WorktreeChange, source Source, cause ProducerCause) <-chan struct{} {
	return processWatchers().debounce.NotifyWorktreeChangesWithCause(ctx, dir, changes, source, cause)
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

// refuseLocked releases d.mu and reports the first change posted after the
// watcher lifetime retired. Retirement seals admission: a producer still
// posting is released after its dependency, which the resource order should
// prevent.
func (d *debouncer) refuseLocked(ctx context.Context, key string) {
	report := !d.retiredWriteReported
	d.retiredWriteReported = true
	d.mu.Unlock()
	if report {
		slog.WarnContext(ctx, "worktree change refused after watcher retirement",
			"root_hash", observability.OpaqueRootHash(key), "reason", RetiredWatcherRefusal)
	}
}

// arm schedules delivery of a newly pending burst.
func (d *debouncer) arm(key string, ent *debounceEntry) {
	deliver := func() { d.deliver(ent.ctx, key, ent) }
	if d.schedule != nil {
		ent.timer = d.schedule(d.delay, deliver)
		return
	}
	ent.timer = time.AfterFunc(d.delay, deliver)
}

// NotifyWorktreeChanges schedules a coalesced WorktreeChanged with structured path facts.
func (d *debouncer) NotifyWorktreeChanges(ctx context.Context, dir string, changes []WorktreeChange, source Source) <-chan struct{} {
	return d.NotifyWorktreeChangesWithCause(ctx, dir, changes, source, "")
}

// NotifyOpeningResync reserves the exact opening epoch for a newly bound
// watcher and schedules its opening resync. If no prior burst is pending, the
// entry carries typed OpeningProvenance; if a prior burst was already pending,
// opening-only provenance is cleared so observers reconcile conservatively.
func (d *debouncer) NotifyOpeningResync(ctx context.Context, dir string, incarnation uint64) (<-chan struct{}, Epoch) {
	if d == nil {
		return nil, Epoch{}
	}
	projectDir := absClean(dir)
	key := rootKey(dir)
	if projectDir == "" || key == "" {
		return nil, Epoch{}
	}
	d.mu.Lock()
	if d.closed {
		d.refuseLocked(ctx, key)
		return nil, Epoch{}
	}
	defer d.mu.Unlock()
	ent := d.pending[key]
	if ent == nil {
		done := make(chan struct{})
		first := d.bus.epochs.begin(key, done)
		flushCtx := context.WithoutCancel(ctx)
		var opening OpeningProvenance
		if incarnation != 0 {
			opening = OpeningProvenance{Incarnation: incarnation, Epoch: first}
		}
		ent = &debounceEntry{
			ctx: flushCtx, root: key, projectDir: projectDir, done: done,
			changes: map[reportedPath]WorktreeChangeKind{{path: ".", source: SourceWatcher}: WorktreeChangeResync},
			cause:   CauseOpeningBind, opening: opening,
			firstEpoch: first, epoch: first, resyncEpoch: first,
		}
		d.pending[key] = ent
		d.active[ent] = struct{}{}
		d.arm(key, ent)
		return ent.done, first
	}
	reserved := d.bus.epochs.advance(key)
	gap := reserved.Value != ent.epoch.Value+1
	ent.epoch = reserved
	ent.cause = mergeProducerCause(mergeProducerCause(ent.cause, ent.afterCause), CauseOpeningBind)
	ent.epochGap = ent.epochGap || ent.afterGap || gap
	clear(ent.changes)
	ent.changes[reportedPath{path: ".", source: SourceWatcher}] = WorktreeChangeResync
	// Merging into an already-pending burst forfeits pure-opening proof.
	ent.opening = OpeningProvenance{}
	ent.resyncEpoch, ent.after, ent.afterCause, ent.afterGap = reserved, nil, "", false
	return ent.done, reserved
}

// NotifyWorktreeChangesWithCause schedules a coalesced WorktreeChanged preserving diagnostic producer provenance.
func (d *debouncer) NotifyWorktreeChangesWithCause(ctx context.Context, dir string, changes []WorktreeChange, source Source, cause ProducerCause) <-chan struct{} {
	if cause == "" {
		cause = defaultProducerCause(source, changes)
	}
	if d == nil {
		Notify(ctx, Event{ProjectDir: dir, Kind: WorktreeChanged, Changes: changes, Source: source, ProducerCause: cause})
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
		d.refuseLocked(ctx, key)
		return nil
	}
	defer d.mu.Unlock()
	ent := d.pending[key]
	if ent == nil {
		done := make(chan struct{})
		first := d.bus.epochs.begin(key, done)
		// Preserve context values after the mutating call returns.
		flushCtx := context.WithoutCancel(ctx)
		ent = &debounceEntry{ctx: flushCtx, root: key, projectDir: projectDir, done: done, changes: map[reportedPath]WorktreeChangeKind{}, cause: cause, firstEpoch: first, epoch: first}
		d.pending[key] = ent
		d.active[ent] = struct{}{}
		d.arm(key, ent)
	}
	if ent != nil && len(ent.changes) > 0 {
		epoch := d.bus.epochs.advance(key)
		gap := epoch.Value != ent.epoch.Value+1
		if ent.resyncEpoch.Value != 0 {
			ent.afterGap = ent.afterGap || gap
			ent.afterCause = mergeProducerCause(ent.afterCause, cause)
		} else {
			ent.epochGap = ent.epochGap || gap
			ent.cause = mergeProducerCause(ent.cause, cause)
		}
		ent.epoch = epoch
	}
	limit := d.maxPaths
	if limit <= 0 {
		limit = MaxDebouncePaths
	}
	for _, change := range normalized {
		key := reportedPath{path: change.Path, source: change.Source}
		pending := ent.changes
		if ent.resyncEpoch.Value != 0 {
			if ent.after == nil {
				ent.after = map[reportedPath]WorktreeChangeKind{}
			}
			pending = ent.after
		}
		collapsed := len(pending) >= limit
		if (change.Path == "." && change.Kind == WorktreeChangeResync) || collapsed {
			// A burst wider than any consumer reconciles path by path is the
			// whole tree; naming the root says so in one entry.
			root := reportedPath{path: ".", source: ent.collapsedSource(change.Source)}
			clear(ent.changes)
			ent.changes[root] = WorktreeChangeResync
			// Merging any real resync or collapse clears pure-opening proof.
			ent.opening = OpeningProvenance{}
			// Fold represented after-causes before clearing so resync A -> ordinary B -> resync A stays mixed.
			ent.cause = mergeProducerCause(ent.cause, ent.afterCause)
			if collapsed {
				ent.collapsed = true
				ent.cause = CauseDebounceCollapse
			} else if !ent.collapsed {
				ent.cause = mergeProducerCause(ent.cause, cause)
			}
			ent.epochGap = ent.epochGap || ent.afterGap
			ent.resyncEpoch, ent.after, ent.afterCause, ent.afterGap = ent.epoch, nil, "", false
			return ent.done
		}
		if previous, found := pending[key]; found {
			pending[key] = mergeWorktreeChangeKind(previous, change.Kind)
		} else {
			pending[key] = change.Kind
		}
	}
	return ent.done
}

// MaxDebouncePaths bounds one flush. Past it the flush names the root, which
// every consumer reads as a whole-tree change.
const MaxDebouncePaths = 65536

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
		d.bus.epochs.finish(key, ent.firstEpoch, ent.done)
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
	opening := ent.opening
	if gap || ent.collapsed {
		opening = OpeningProvenance{}
	}
	d.bus.notify(ctx, Event{
		ProjectDir: debounceDeliveryDir(ent.root, ent.projectDir), Kind: WorktreeChanged, Changes: worktreeChanges(ent.changes),
		ProducerCause: ent.cause, DebounceCollapsed: ent.collapsed, FirstWorktreeEpoch: first,
		WorktreeEpoch: last.Value, EpochBootID: last.BootID, Opening: opening,
	})
	if len(ent.after) == 0 {
		return
	}
	first = ent.resyncEpoch.Value + 1
	if ent.afterGap {
		first = ent.epoch.Value
	}
	// Revalidate the delivery folder: an observer may have retargeted or
	// removed the alias during the resync delivery.
	d.bus.notify(ctx, Event{
		ProjectDir: debounceDeliveryDir(ent.root, ent.projectDir), Kind: WorktreeChanged, Changes: worktreeChanges(ent.after),
		ProducerCause: ent.afterCause, FirstWorktreeEpoch: first,
		WorktreeEpoch: ent.epoch.Value, EpochBootID: ent.epoch.BootID,
	})
}

// collapsedSource attributes a burst that stops naming paths. A watcher report
// among them may be an outside edit, so the whole tree is then the watcher's.
func (ent *debounceEntry) collapsedSource(latest Source) Source {
	for _, reports := range []map[reportedPath]WorktreeChangeKind{ent.changes, ent.after} {
		for report := range reports {
			if report.source == SourceWatcher {
				return SourceWatcher
			}
		}
	}
	return latest
}

func worktreeChanges(reports map[reportedPath]WorktreeChangeKind) []WorktreeChange {
	changes := make([]WorktreeChange, 0, len(reports))
	for report, kind := range reports {
		changes = append(changes, WorktreeChange{Path: report.path, Kind: kind, Source: report.source})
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

const (
	// maxPendingInspectEntries and maxPendingInspectPaths bound the work done
	// under the debouncer lock when a reader asks for pending changes. Past
	// them the reader reconciles as if the changes were unknown, so the values
	// trade lock hold time against extra reconciliation and never correctness.
	maxPendingInspectEntries = 64
	maxPendingInspectPaths   = 256
)

// PendingDebounceChangesByKey reports whether every generation in (since, live]
// on the shared worktree stream is contiguously accounted for by active
// debounced bursts with explicit, non-collapsed, non-resync path changes. Uses
// a pre-resolved physical key so no filesystem I/O runs under locks.
func PendingDebounceChangesByKey(key string, since Epoch) (Epoch, []WorktreeChange, bool) {
	return processWatchers().debounce.pendingChangesAfterByKey(key, since, CurrentEpochByKey)
}

// PendingCredentialDebounceChangesByKey is the credential-only stream
// counterpart of PendingDebounceChangesByKey.
func PendingCredentialDebounceChangesByKey(key string, since Epoch) (Epoch, []WorktreeChange, bool) {
	return processWatchers().credDebounce.pendingChangesAfterByKey(key, since, CurrentCredentialEpochByKey)
}

func (d *debouncer) pendingChangesAfterByKey(key string, since Epoch, currentEpoch func(string) Epoch) (Epoch, []WorktreeChange, bool) {
	if key == "" {
		return Epoch{}, nil, false
	}
	live := currentEpoch(key)
	if since == live {
		return live, nil, true
	}
	if d == nil || since.BootID == "" || since.BootID != live.BootID || live.Value < since.Value {
		return live, nil, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	// Re-read live under d.mu (no filesystem calls) so no new debounced burst
	// can advance epoch without also being present in d.active.
	live = currentEpoch(key)
	if since == live {
		return live, nil, true
	}
	if since.BootID != live.BootID || live.Value < since.Value {
		return live, nil, false
	}
	type span struct {
		first uint64
		last  uint64
		ent   *debounceEntry
	}
	var spans []span
	totalPaths := 0
	for ent := range d.active {
		if ent.root != key {
			continue
		}
		if ent.epoch.BootID != since.BootID || ent.epoch.Value <= since.Value {
			continue
		}
		if ent.collapsed || ent.resyncEpoch.Value != 0 || ent.epochGap || ent.afterGap || len(ent.changes) == 0 {
			return live, nil, false
		}
		totalPaths += len(ent.changes)
		if len(spans) >= maxPendingInspectEntries || totalPaths > maxPendingInspectPaths {
			return live, nil, false
		}
		spans = append(spans, span{first: ent.firstEpoch.Value, last: ent.epoch.Value, ent: ent})
	}
	if len(spans) == 0 {
		return live, nil, false
	}
	slices.SortFunc(spans, func(a, b span) int {
		return cmp.Compare(a.first, b.first)
	})
	covered := since.Value
	out := make([]WorktreeChange, 0, totalPaths)
	for _, sp := range spans {
		if sp.first > covered+1 {
			return live, nil, false
		}
		if sp.last > covered {
			covered = sp.last
		}
		out = append(out, worktreeChanges(sp.ent.changes)...)
	}
	if covered < live.Value {
		return live, nil, false
	}
	return live, out, true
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
