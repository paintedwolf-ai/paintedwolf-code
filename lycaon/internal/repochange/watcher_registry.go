package repochange

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/workscope"
)

// watchFence coordinates an in-flight Ensure opening or replacement against a
// concurrent CloseRoot without retaining per-path state after completion.
type watchFence struct {
	retired bool
}

// watcherRegistry tracks per-project-dir worktree watchers.
type watcherRegistry struct {
	mu    sync.Mutex
	byDir map[string]*worktreeWatcher
	// aliases maps each caller-supplied cleaned absolute path passed to Ensure
	// to the physical rootKey it bound, so CloseRoot and re-Ensure after symlink
	// removal or retargeting still locate and retire the originally bound watcher.
	aliases map[string]string
	// fences tracks only currently in-flight Ensure openings and replacements
	// keyed by canonical root; entries are removed on completion or CloseRoot so
	// closed paths never accumulate in memory.
	fences      map[string]map[*watchFence]struct{}
	attachments *attachmentRegistry
	maxDirs     int
	// budget is process-wide: one descriptor pool for every worktree watcher.
	budget         *descriptors.WatchRegistrations
	credConsumers  map[string]int
	credRegGen     map[string]uint64
	incarnationSeq uint64
	closed         bool
	work           workscope.Group
	debounce       *debouncer
	credDebounce   *debouncer
}

// newWatcherRegistryWithAttachments returns an empty registry that answers
// attachment questions from attachments.
func newWatcherRegistryWithAttachments(attachments *attachmentRegistry) *watcherRegistry {
	if attachments == nil {
		attachments = &attachmentRegistry{}
	}
	return &watcherRegistry{
		byDir:         map[string]*worktreeWatcher{},
		aliases:       map[string]string{},
		fences:        map[string]map[*watchFence]struct{}{},
		attachments:   attachments,
		credConsumers: map[string]int{},
		credRegGen:    map[string]uint64{},
		maxDirs:       descriptors.MaxWatchDirectories,
		budget:        descriptors.NewWatchRegistrations(descriptors.MaxWatchDirectories),
		debounce:      newDebouncer(DefaultDebounce),
		credDebounce:  newStreamDebouncer(DefaultDebounce, credentialBus),
	}
}

func (r *watcherRegistry) addFenceLocked(key string) *watchFence {
	if r.fences == nil {
		r.fences = map[string]map[*watchFence]struct{}{}
	}
	fence := &watchFence{}
	set := r.fences[key]
	if set == nil {
		set = map[*watchFence]struct{}{}
		r.fences[key] = set
	}
	set[fence] = struct{}{}
	return fence
}

func (r *watcherRegistry) removeFenceLocked(key string, fence *watchFence) {
	set := r.fences[key]
	if set == nil {
		return
	}
	delete(set, fence)
	if len(set) == 0 {
		delete(r.fences, key)
	}
}

func (r *watcherRegistry) retireFencesLocked(key string) {
	for fence := range r.fences[key] {
		fence.retired = true
	}
	delete(r.fences, key)
}

// WatchDirectory is a catalog-discovered directory and its immediate width.
type WatchDirectory struct {
	Path       string
	EntryCount int
}

// EnsureRoot starts watching a root.
func EnsureRoot(ctx context.Context, root string) { processWatchers().Ensure(ctx, root) }

// SeedExistingWatch registers catalog directories only when root already holds
// an active watcher, so delayed seeding never resurrects a closed root watch.
func SeedExistingWatch(ctx context.Context, root string, directories []WatchDirectory) {
	processWatchers().SeedExisting(ctx, root, directories)
}

// CoverageRevalidationInterval bounds how stale an unwatched subtree may be.
// A consumer whose root coverage is incomplete trusts events for this long
// after its last walk, then walks again. Every disk-backed consumer of a root
// shares this one interval.
const CoverageRevalidationInterval = 15 * time.Minute

// WatchCoverage describes watcher completeness for one root.
// Epoch equality is reliable only when Complete is true.
type WatchCoverage struct {
	Root     string
	Watching bool
	Watched  int
	// Truncated counts unregistered directories.
	Truncated int
	// PolicyUnwatched counts lazy boundary roots, not unknown missing registrations.
	PolicyUnwatched int
	Complete        bool
	// Faulted means the platform stream reported an error; events since then
	// may be missing.
	Faulted bool
	// Overflows counts dropped-event windows the stream has already closed
	// with a resync.
	Overflows int
	// WatchLimit means the kernel refused the last registration because the
	// per-user watch limit is reached.
	WatchLimit bool
	// Recursive means one root registration observes every descendant, so
	// Watched counts registrations rather than covered directories.
	Recursive bool
	// Incarnation uniquely identifies one physical watcher binding in this process.
	Incarnation uint64
	// Opened is the generation of the watch's opening resync; every later
	// change reaches observers as an event.
	Opened Epoch
	stream uint64
}

// Continuity identifies uninterrupted coverage in this process. Zero means
// unknown. Replacing a watch or restoring truncated coverage starts a new
// interval. Persist this token only with its corresponding boot epoch.
func (c WatchCoverage) Continuity() uint64 { return c.stream }

// SameContinuity reports whether snapshots share one coverage interval.
// Check Complete separately. An alias can move between equal numeric epochs.
func (c WatchCoverage) SameContinuity(other WatchCoverage) bool {
	return c.stream != 0 && c.stream == other.stream
}

// Coverage reports one root's watch registration state.
func Coverage(root string) WatchCoverage { return processWatchers().Coverage(root) }

// NotifyCoverageResync tells observers whose state predates root's watch that
// they may have missed changes. A healthy watch stamps the resync with its
// opening: every change after it reaches observers as an event.
func NotifyCoverageResync(ctx context.Context, root string) {
	processWatchers().NotifyCoverageResync(ctx, root)
}

// NotifyCoverageResync is the instance form of the package-level NotifyCoverageResync.
func (r *watcherRegistry) NotifyCoverageResync(ctx context.Context, root string) {
	key := rootKey(root)
	if r != nil && key != "" {
		r.mu.Lock()
		w := r.byDir[key]
		r.mu.Unlock()
		if w != nil {
			w.waitOpeningReservation(ctx)
		}
	}
	ev := Event{ProjectDir: root, Kind: WorktreeChanged, Source: SourceWatcher, ProducerCause: CauseCoverageResync,
		Changes: []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}}
	if c := r.Coverage(root); c.Watching && !c.Faulted && c.Truncated == 0 && c.Incarnation != 0 && c.Opened.BootID != "" && c.Opened.Value != 0 {
		ev.Opening = OpeningProvenance{Incarnation: c.Incarnation, Epoch: c.Opened}
	}
	Notify(ctx, ev)
}

// Coverage reports one root's watch registration state.
func (r *watcherRegistry) Coverage(root string) WatchCoverage {
	key := rootKey(root)
	out := WatchCoverage{Root: key}
	if r == nil || key == "" {
		return out
	}
	r.mu.Lock()
	w := r.byDir[key]
	r.mu.Unlock()
	if w == nil {
		return out
	}
	return w.coverage()
}

// DirWatched reports whether one root-relative directory is watched.
func DirWatched(root, dir string) bool { return processWatchers().DirWatched(root, dir) }

// DirWatched reports whether one root-relative directory holds a live watch
// registration.
func (r *watcherRegistry) DirWatched(root, dir string) bool {
	if r == nil {
		return false
	}
	key := rootKey(root)
	if key == "" {
		return false
	}
	r.mu.Lock()
	w := r.byDir[key]
	r.mu.Unlock()
	if w == nil {
		return false
	}
	target := watchTarget(w.root, dir)
	if target == "" {
		return false
	}
	return w.watchesDir(target)
}

// watchTarget resolves a root-relative directory to the absolute path a watcher
// registers it under, or "" when the directory escapes the root.
func watchTarget(root, dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" || dir == "." {
		return root
	}
	target := filepath.Clean(filepath.Join(root, filepath.FromSlash(dir)))
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return ""
	}
	return target
}

func (r *watcherRegistry) hasAliasLocked(key string) bool {
	for _, bound := range r.aliases {
		if bound == key {
			return true
		}
	}
	return false
}

func (r *watcherRegistry) detachWatcherLocked(key string) *worktreeWatcher {
	r.retireFencesLocked(key)
	w := r.byDir[key]
	delete(r.byDir, key)
	for alias, bound := range r.aliases {
		if bound == key {
			delete(r.aliases, alias)
		}
	}
	return w
}

// Ensure starts watching projectDir if not already. Work whose context is
// done opens nothing.
func (r *watcherRegistry) Ensure(ctx context.Context, projectDir string) {
	r.ensure(ctx, projectDir, false)
}

func (r *watcherRegistry) ensure(ctx context.Context, projectDir string, requireAttached bool) {
	if r == nil {
		return
	}
	abs := absClean(projectDir)
	key := rootKey(projectDir)
	if abs == "" || key == "" {
		return
	}
	if info, err := os.Stat(key); err != nil || !info.IsDir() {
		return
	}
	if sourcescope.ObservedOnDemand(key) {
		return
	}
	r.mu.Lock()
	// Under the lock, so work its owner cancels before CloseRoot cannot
	// reopen the root afterwards.
	if r.closed || ctx.Err() != nil {
		r.mu.Unlock()
		return
	}
	if r.aliases == nil {
		r.aliases = map[string]string{}
	}
	var staleWatcher *worktreeWatcher
	if prevKey, ok := r.aliases[abs]; ok && prevKey != key {
		delete(r.aliases, abs)
		if !r.hasAliasLocked(prevKey) {
			if prev := r.byDir[prevKey]; prev != nil && prev.root == abs {
				staleWatcher = r.detachWatcherLocked(prevKey)
			}
		}
	}
	if staleWatcher != nil {
		r.mu.Unlock()
		staleWatcher.close()
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return
		}
	}
	if existing, ok := r.byDir[key]; ok {
		r.aliases[abs] = key
		r.mu.Unlock()
		existing.waitOpeningReservation(ctx)
		if !existing.needsRebind() {
			return
		}
		r.mu.Lock()
		if r.closed || r.byDir[key] != existing {
			r.mu.Unlock()
			return
		}
		delete(r.byDir, key)
		fence := r.addFenceLocked(key)
		r.mu.Unlock()
		existing.close()
		r.mu.Lock()
		r.removeFenceLocked(key, fence)
		// A concurrent CloseRoot retires fence, invalidating this replacement.
		if r.closed || fence.retired || r.byDir[key] != nil {
			r.yieldToConcurrentWatchLocked(ctx, abs, key)
			return
		}
	}
	if requireAttached || r.attachments.isReleased(key) {
		fence := r.addFenceLocked(key)
		r.mu.Unlock()
		allowed := allowsRootWatch(ctx, r.attachments.snapshot(), key)
		r.mu.Lock()
		r.removeFenceLocked(key, fence)
		if !allowed || r.closed || ctx.Err() != nil || fence.retired || r.byDir[key] != nil {
			r.yieldToConcurrentWatchLocked(ctx, abs, key)
			return
		}
		r.attachments.clearReleased(key)
	}
	w, err := newWorktreeWatcher(abs, r.maxDirs, r.budget)
	if err != nil {
		r.mu.Unlock()
		if !errors.Is(err, descriptors.ErrCapacity) && !errors.Is(err, syscall.ENOSPC) {
			slog.WarnContext(ctx, "worktree watch could not start", "root_hash", observability.OpaqueRootHash(key), "error_class", watchErrorClass(err))
		}
		return
	}
	w.key = key
	w.startup.begin()
	w.refs.work = &r.work
	r.incarnationSeq++
	w.incarnation = r.incarnationSeq
	if r.credConsumers[key] > 0 {
		w.cred.registered = true
		w.cred.appliedGen = r.credRegGen[key]
		if _, ok := w.watched[w.root]; ok {
			if w.watchOwners == nil {
				w.watchOwners = map[string]watchConsumers{}
			}
			w.watchOwners[w.root] = w.consumersOfLocked(w.root) | watchConsumerCredential
		}
	}
	if r.debounce == nil {
		r.debounce = newDebouncer(DefaultDebounce)
	}
	if r.credDebounce == nil {
		r.credDebounce = newStreamDebouncer(DefaultDebounce, credentialBus)
	}
	w.debounce = r.debounce
	w.cred.debounce = r.credDebounce
	loopCtx, finish, err := r.work.Begin(context.WithoutCancel(ctx))
	if err != nil {
		w.close()
		r.mu.Unlock()
		return
	}
	w.loopContext = loopCtx
	r.byDir[key] = w
	r.aliases[abs] = key
	r.mu.Unlock()
	// Reserve the exact opening epoch before returning so concurrent callers
	// never sample a later CurrentEpoch or take a cut before the opening cut.
	initial, reserved := w.debounce.NotifyOpeningResync(loopCtx, abs, w.incarnation)
	w.mu.Lock()
	if !w.closed && reserved.Value != 0 {
		w.opened = reserved
	} else if !w.closed {
		w.faulted = true
		w.lossEpoch++
	}
	openingReady := w.startup.finishOpening()
	var earlyReady chan struct{}
	if initial == nil {
		earlyReady = w.startup.finish()
	}
	w.mu.Unlock()
	if openingReady != nil {
		close(openingReady)
	}
	if earlyReady != nil {
		close(earlyReady)
	}
	coverage := w.coverage()
	slog.InfoContext(ctx, "worktree watch bound",
		"root_hash", observability.OpaqueRootHash(key), "recursive", coverage.Recursive, "complete", coverage.Complete)
	if initial == nil {
		finish()
		return
	}
	go func() {
		defer finish()
		w.loop(loopCtx, initial)
	}()
}

// yieldToConcurrentWatchLocked releases r.mu and, when another caller opened
// key meanwhile, binds abs to that watch and waits for its opening like any
// later caller.
func (r *watcherRegistry) yieldToConcurrentWatchLocked(ctx context.Context, abs, key string) {
	opened := r.byDir[key]
	if opened != nil {
		r.aliases[abs] = key
	}
	r.mu.Unlock()
	if opened != nil {
		opened.waitOpeningReservation(ctx)
	}
}

// SeedExisting extends an already-active root watcher without creating one if
// the root has been closed or retired.
func (r *watcherRegistry) SeedExisting(ctx context.Context, root string, directories []WatchDirectory) {
	if r == nil {
		return
	}
	key := rootKey(root)
	if key == "" {
		return
	}
	r.mu.Lock()
	w := r.byDir[key]
	r.mu.Unlock()
	if w == nil {
		return
	}
	r.seedWatcher(ctx, key, w, directories)
}

func (r *watcherRegistry) seedWatcher(ctx context.Context, key string, w *worktreeWatcher, directories []WatchDirectory) {
	if len(directories) == 0 {
		return
	}
	uniqueBoundaries := map[string]struct{}{}
	filtered := make([]WatchDirectory, 0, len(directories))
	for _, directory := range directories {
		dirKey := rootKey(directory.Path)
		if dirKey == "" {
			continue
		}
		rel, ok := relWithinRoot(key, dirKey)
		if !ok {
			continue
		}
		if boundary := firstBoundaryRoot(w.scope, rel); boundary != "" {
			uniqueBoundaries[boundary] = struct{}{}
			continue
		}
		targetPath := w.root
		if rel != "." {
			targetPath = filepath.Join(w.root, filepath.FromSlash(rel))
		}
		filtered = append(filtered, WatchDirectory{Path: targetPath, EntryCount: directory.EntryCount})
	}
	w.mu.Lock()
	w.policyUnwatched = len(uniqueBoundaries)
	w.mu.Unlock()
	eligible := watchOrder(w.root, filtered)
	// An empty catalog cannot resolve an existing coverage shortfall.
	if len(eligible) == 0 {
		return
	}
	missing := 0
	// The root is excluded from eligible; retry it with its live descriptor cost.
	if w.addMeasuredDir(w.root) != addRegistered {
		missing++
	}
	// A recursive root stream already observes every catalog directory; the
	// only registration that can fall short is the root itself.
	if w.recursive {
		w.setTruncated(missing)
		return
	}
	for i, directory := range eligible {
		outcome := w.addDir(directory.path, descriptors.DirectoryCost(directory.entryCount))
		if outcome == addFailed {
			missing++
		}
		if outcome == addExhausted {
			// Everything from here on is unwatched, not merely this directory.
			missing += len(eligible) - i
			break
		}
	}
	w.setTruncated(missing)
	coverage := w.coverage()
	slog.InfoContext(ctx, "worktree watch seeded",
		"root_hash", observability.OpaqueRootHash(key), "directories", len(eligible), "watched", coverage.Watched, "unwatched", coverage.Truncated)
}

// seedCandidate is one registrable catalog directory and its sort depth.
type seedCandidate struct {
	path       string
	entryCount int
	depth      int
}

// watchOrder prioritizes shallow directories when capacity is limited.
func watchOrder(root string, directories []WatchDirectory) []seedCandidate {
	out := make([]seedCandidate, 0, len(directories))
	for _, directory := range directories {
		path := filepath.Clean(directory.Path)
		if path == root {
			continue
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		relSlash := filepath.ToSlash(rel)
		if descriptors.DirectoryCost(directory.EntryCount) > descriptors.DirectoryCostCeiling() {
			continue
		}
		out = append(out, seedCandidate{
			path: path, entryCount: directory.EntryCount, depth: pathDepth(relSlash),
		})
	}
	slices.SortStableFunc(out, func(a, b seedCandidate) int {
		if order := cmp.Compare(a.depth, b.depth); order != 0 {
			return order
		}
		return cmp.Compare(a.path, b.path)
	})
	return out
}

// pathDepth sorts the root before its descendants.
func pathDepth(relSlash string) int {
	if relSlash == "." || relSlash == "" {
		return 0
	}
	return strings.Count(relSlash, "/") + 1
}

// CloseAll releases every watcher.
func (r *watcherRegistry) CloseAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	r.work.Seal()
	for k := range r.fences {
		r.retireFencesLocked(k)
	}
	for k, w := range r.byDir {
		w.close()
		delete(r.byDir, k)
	}
	clear(r.aliases)
}

// CloseRoot releases one root's watcher and descriptor budget.
func (r *watcherRegistry) CloseRoot(root string) {
	if r == nil {
		return
	}
	abs := absClean(root)
	if abs == "" {
		return
	}
	r.mu.Lock()
	key, hadAlias := r.aliases[abs]
	if hadAlias {
		delete(r.aliases, abs)
		if rootKey(root) != key && r.hasAliasLocked(key) {
			r.mu.Unlock()
			return
		}
	} else {
		key = rootKey(root)
	}
	if key == "" {
		r.mu.Unlock()
		return
	}
	w := r.detachWatcherLocked(key)
	r.mu.Unlock()
	if w != nil {
		w.close()
	}
}

// CloseRoot releases one process-wide root watcher without joining its callbacks.
func CloseRoot(root string) { processWatchers().CloseRoot(root) }
