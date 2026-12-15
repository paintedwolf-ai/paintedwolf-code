package repochange

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultDebounce is the coalesce window for WorktreeChanged bursts.
const DefaultDebounce = 75 * time.Millisecond

// debounceStream binds a debouncer to an epoch sequence and observer bus.
type debounceStream struct {
	begin  func(root string, done chan struct{}) Epoch
	finish func(root string, epoch Epoch, done chan struct{})
	next   func(root string) Epoch
	notify func(ctx context.Context, ev Event)
}

var (
	sharedDebounceStream = debounceStream{
		begin:  beginPublication,
		finish: finishPublication,
		next:   Advance,
		notify: Notify,
	}
	credentialDebounceStream = debounceStream{
		begin:  beginCredentialPublication,
		finish: finishCredentialPublication,
		next:   AdvanceCredentialEpoch,
		notify: NotifyCredential,
	}
)

// debouncer coalesces WorktreeChanged Notify calls per project dir.
type debouncer struct {
	delay    time.Duration
	maxPaths int
	stream   debounceStream

	mu      sync.Mutex
	pending map[string]*debounceEntry
	active  map[*debounceEntry]struct{}
	closed  bool
	// flushed records when each dir last delivered, so a consumer that trusts
	// delivered events can wait for the pipeline to drain first.
	flushed map[string]time.Time
	// wait pauses WaitQuiet for one interval; nil falls back to QuietWaitForTest
	// or waitTimer.
	wait func(context.Context, time.Duration) bool
}

// QuietWaitForTest overrides WaitQuiet's timed-wait function when a debouncer
// has no instance-specific wait configured.
var QuietWaitForTest atomic.Pointer[func(context.Context, time.Duration) bool]

func (d *debouncer) waitFn() func(context.Context, time.Duration) bool {
	d.mu.Lock()
	fn := d.wait
	d.mu.Unlock()
	if fn != nil {
		return fn
	}
	if override := QuietWaitForTest.Load(); override != nil {
		return *override
	}
	return waitTimer
}

func waitTimer(ctx context.Context, pause time.Duration) bool {
	timer := time.NewTimer(pause)
	select {
	case <-ctx.Done():
		timer.Stop()
		return false
	case <-timer.C:
		return true
	}
}

// WaitQuiet blocks until dir has had no pending burst for grace, or until
// maxWait elapses. It is the timed-wait fallback for roots whose watcher
// barrier cannot be proven; callers with a provable barrier use
// SettleRootStatus instead.
func WaitQuiet(ctx context.Context, dir string, grace, maxWait time.Duration) bool {
	return processWatchers().debounce.WaitQuiet(ctx, dir, grace, maxWait)
}

// WaitQuiet is the instance form of the package-level WaitQuiet.
func (d *debouncer) WaitQuiet(ctx context.Context, dir string, grace, maxWait time.Duration) bool {
	if d == nil {
		return true
	}
	if maxWait <= 0 {
		return false
	}
	key := physicalDir(dir)
	if key == "" {
		return false
	}
	started := time.Now()
	deadline := started.Add(maxWait)
	for {
		d.mu.Lock()
		_, busy := d.pending[key]
		for entry := range d.active {
			busy = busy || entry.root == key
		}
		last := d.flushed[key]
		d.mu.Unlock()
		if last.Before(started) {
			// Fallback for roots without a provable watcher barrier: a write
			// that landed just before the call may still be in flight on the
			// platform stream, so the grace runs from the call itself.
			last = started
		}
		quietFor := time.Since(last)
		if !busy && quietFor >= grace {
			return true
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		pause := grace - quietFor
		if busy || pause <= 0 {
			pause = d.currentDelay() / 4
		}
		if pause > remaining {
			pause = remaining
		}
		if !d.waitFn()(ctx, pause) {
			return false
		}
	}
}

type debounceEntry struct {
	ctx        context.Context
	timer      *time.Timer
	root       string
	projectDir string
	done       chan struct{}
	changes    map[string]WorktreeChangeKind
	source     Source
	cause      ProducerCause
	collapsed  bool
	opening    OpeningProvenance
	firstEpoch Epoch
	epochGap   bool
	epoch      Epoch
	// A resync covers the changes accepted up to resyncEpoch; later changes
	// stay paths so observers can apply them after the resync.
	resyncEpoch Epoch
	after       map[string]WorktreeChangeKind
	afterCause  ProducerCause
	afterGap    bool
}

// newDebouncer returns a coalescing Notify helper. delay ≤ 0 uses DefaultDebounce.
func newDebouncer(delay time.Duration) *debouncer {
	return newStreamDebouncer(delay, sharedDebounceStream)
}

func newStreamDebouncer(delay time.Duration, stream debounceStream) *debouncer {
	if delay <= 0 {
		delay = DefaultDebounce
	}
	if stream.notify == nil {
		stream = sharedDebounceStream
	}
	return &debouncer{delay: delay, stream: stream, pending: map[string]*debounceEntry{}, active: map[*debounceEntry]struct{}{}, flushed: map[string]time.Time{}}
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

// NotifyCredentialChangesDebouncedWithCause merges structured credential-stream path changes with an explicit diagnostic cause.
func NotifyCredentialChangesDebouncedWithCause(ctx context.Context, dir string, changes []WorktreeChange, source Source, cause ProducerCause) <-chan struct{} {
	return processWatchers().credDebounce.NotifyWorktreeChangesWithCause(ctx, dir, changes, source, cause)
}

// NotifyWorktree schedules a coalesced WorktreeChanged for dir.
func (d *debouncer) NotifyWorktree(ctx context.Context, dir string, paths []string, source Source) {
	changes := make([]WorktreeChange, 0, len(paths))
	for _, path := range paths {
		changes = append(changes, WorktreeChange{Path: path, Kind: WorktreeChangeUnknown})
	}
	d.NotifyWorktreeChanges(ctx, dir, changes, source)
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
	stream := d.stream
	if stream.notify == nil {
		stream = sharedDebounceStream
	}
	projectDir := canonicalDir(dir)
	key := physicalDir(dir)
	if projectDir == "" || key == "" {
		return nil, Epoch{}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, Epoch{}
	}
	ent := d.pending[key]
	if ent == nil {
		done := make(chan struct{})
		first := stream.begin(key, done)
		flushCtx := context.WithoutCancel(ctx)
		var opening OpeningProvenance
		if incarnation != 0 {
			opening = OpeningProvenance{Incarnation: incarnation, Epoch: first}
		}
		ent = &debounceEntry{
			ctx: flushCtx, root: key, projectDir: projectDir, done: done,
			changes: map[string]WorktreeChangeKind{".": WorktreeChangeResync},
			source:  SourceWatcher, cause: CauseOpeningBind, opening: opening,
			firstEpoch: first, epoch: first, resyncEpoch: first,
		}
		d.pending[key] = ent
		d.active[ent] = struct{}{}
		ent.timer = time.AfterFunc(d.delay, func() {
			d.deliver(ent.ctx, key, ent)
		})
		return ent.done, first
	}
	reserved := stream.next(key)
	gap := reserved.Value != ent.epoch.Value+1
	ent.epoch = reserved
	ent.cause = mergeProducerCause(mergeProducerCause(ent.cause, ent.afterCause), CauseOpeningBind)
	ent.epochGap = ent.epochGap || ent.afterGap || gap
	clear(ent.changes)
	ent.changes["."] = WorktreeChangeResync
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
	stream := d.stream
	if stream.notify == nil {
		stream = sharedDebounceStream
	}
	projectDir := canonicalDir(dir)
	key := physicalDir(dir)
	if projectDir == "" || key == "" {
		return nil
	}
	if source == "" {
		source = SourceMutation
	}
	normalized := normalizeDebouncedChanges(projectDir, key, changes, source)
	if len(normalized) == 0 {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	ent := d.pending[key]
	if ent == nil {
		done := make(chan struct{})
		first := stream.begin(key, done)
		// Preserve context values after the mutating call returns.
		flushCtx := context.WithoutCancel(ctx)
		ent = &debounceEntry{ctx: flushCtx, root: key, projectDir: projectDir, done: done, changes: map[string]WorktreeChangeKind{}, source: source, cause: cause, firstEpoch: first, epoch: first}
		d.pending[key] = ent
		d.active[ent] = struct{}{}
		ent.timer = time.AfterFunc(d.delay, func() {
			d.deliver(ent.ctx, key, ent)
		})
	}
	if ent != nil && len(ent.changes) > 0 {
		epoch := stream.next(key)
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
	// Prefer mutation over watcher when a burst mixes sources.
	if source == SourceMutation || ent.source == "" {
		ent.source = source
	}
	limit := d.maxPaths
	if limit <= 0 {
		limit = maxDebouncePaths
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
		collapsed := len(pending) >= limit
		if (path == "." && change.Kind == WorktreeChangeResync) || collapsed {
			// A burst wider than any consumer reconciles path by path is the
			// whole tree; naming the root says so in one entry.
			clear(ent.changes)
			ent.changes["."] = WorktreeChangeResync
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

func (d *debouncer) deliver(ctx context.Context, key string, ent *debounceEntry) {
	stream := d.stream
	if stream.notify == nil {
		stream = sharedDebounceStream
	}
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
		d.flushed[key] = time.Now()
		stream.finish(key, ent.firstEpoch, ent.done)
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
	var openedEpoch uint64
	if gap || ent.collapsed || !opening.Valid() {
		opening = OpeningProvenance{}
	} else {
		openedEpoch = opening.Epoch.Value
	}
	stream.notify(ctx, Event{
		ProjectDir: ent.projectDir, Kind: WorktreeChanged, Changes: worktreeChanges(ent.changes),
		Source: ent.source, ProducerCause: ent.cause, DebounceCollapsed: ent.collapsed, FirstWorktreeEpoch: first,
		WorktreeEpoch: last.Value, EpochBootID: last.BootID, Opening: opening, OpenedEpoch: openedEpoch,
	})
	if len(ent.after) == 0 {
		return
	}
	first = ent.resyncEpoch.Value + 1
	if ent.afterGap {
		first = ent.epoch.Value
	}
	stream.notify(ctx, Event{
		ProjectDir: ent.projectDir, Kind: WorktreeChanged, Changes: worktreeChanges(ent.after),
		Source: ent.source, ProducerCause: ent.afterCause, FirstWorktreeEpoch: first,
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
	key := physicalDir(dir)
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
	// maxPendingInspectEntries and maxPendingInspectPaths bound lock-held
	// inspection of active debounce bursts; larger bursts fall back conservatively.
	maxPendingInspectEntries = 64
	maxPendingInspectPaths   = 256
)

// PendingDebounceChanges reports whether every generation in (since, live] on
// the shared worktree stream is contiguously accounted for by active debounced
// bursts with explicit, non-collapsed, non-resync path changes. Any gap,
// resync, collapse, bound overflow, or non-debounced generation returns ok=false.
func PendingDebounceChanges(dir string, since Epoch) (Epoch, []WorktreeChange, bool) {
	return PendingDebounceChangesByKey(physicalDir(dir), since)
}

// PendingDebounceChangesByKey is the pre-resolved-key variant of
// PendingDebounceChanges that performs no filesystem I/O under locks.
func PendingDebounceChangesByKey(key string, since Epoch) (Epoch, []WorktreeChange, bool) {
	return processWatchers().debounce.pendingChangesAfterByKey(key, since, CurrentEpochByKey)
}

// PendingCredentialDebounceChanges is the credential-only stream counterpart of
// PendingDebounceChanges.
func PendingCredentialDebounceChanges(dir string, since Epoch) (Epoch, []WorktreeChange, bool) {
	return PendingCredentialDebounceChangesByKey(physicalDir(dir), since)
}

// PendingCredentialDebounceChangesByKey is the pre-resolved-key variant of
// PendingCredentialDebounceChanges that performs no filesystem I/O under locks.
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
		for path, kind := range sp.ent.changes {
			out = append(out, WorktreeChange{Path: path, Kind: kind})
		}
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
		if ent.timer.Stop() {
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
