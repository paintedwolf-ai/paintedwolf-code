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

// replacementFence coordinates an in-flight Ensure replacement against a
// concurrent CloseRoot without retaining per-path state after completion.
type replacementFence struct {
	retired bool
}

// watcherRegistry tracks per-project-dir worktree watchers.
type watcherRegistry struct {
	mu    sync.Mutex
	byDir map[string]*worktreeWatcher
	// replacing tracks only currently in-flight Ensure replacements keyed by
	// canonical root; entries are removed on completion or CloseRoot so closed
	// paths never accumulate in memory.
	replacing map[string]*replacementFence
	maxDirs   int
	// budget is process-wide: one descriptor pool for every worktree watcher.
	budget         *descriptors.WatchRegistrations
	repositories   *repositoryWatches
	credConsumers  map[string]int
	credRegGen     map[string]uint64
	incarnationSeq uint64
	closed         bool
	work           workscope.Group
	debounce       *debouncer
	credDebounce   *debouncer
}

// newWatcherRegistry returns an empty registry.
func newWatcherRegistry() *watcherRegistry {
	return &watcherRegistry{
		byDir:         map[string]*worktreeWatcher{},
		replacing:     map[string]*replacementFence{},
		credConsumers: map[string]int{},
		credRegGen:    map[string]uint64{},
		maxDirs:       descriptors.MaxWatchDirectories,
		budget:        descriptors.NewWatchRegistrations(descriptors.MaxWatchDirectories),
		debounce:      newDebouncer(DefaultDebounce),
		credDebounce:  newStreamDebouncer(DefaultDebounce, credentialBus),
	}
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

// WatchCoverage describes watcher completeness for one root. An equal epoch
// proves that no file changed only when Complete is true, and that no Git state
// changed only when GitComplete is.
type WatchCoverage struct {
	Root     string
	Watching bool
	Watched  int
	// Truncated counts unregistered directories.
	Truncated int
	// PolicyUnwatched counts lazy boundary roots, not unknown missing registrations.
	PolicyUnwatched int
	Complete        bool
	// GitComplete is false while a root is opening, until it has joined the watch
	// of its repository, and while a folder of the repository's refs, index or
	// logs has no watch or could not be read. It is also false when it is not
	// known which repository holds the root, or when that is decided in a folder
	// above it. CompareUnwatchedGit reports what changed there.
	GitComplete bool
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
	key := canonicalDir(root)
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
	key := canonicalDir(root)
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

// CompareUnwatchedGit compares the Git files of root that have no watch and
// reports what changed. A reader of Git state calls it when GitComplete is false.
func CompareUnwatchedGit(ctx context.Context, root string) {
	processWatchers().compareUnwatchedGit(ctx, root)
}

func (r *watcherRegistry) compareUnwatchedGit(ctx context.Context, root string) {
	r.mu.Lock()
	w := r.byDir[canonicalDir(root)]
	r.mu.Unlock()
	if w == nil {
		return
	}
	w.refs.compareUnwatched(ctx)
}

// DirWatched reports whether one root-relative directory is watched.
func DirWatched(root, dir string) bool { return processWatchers().DirWatched(root, dir) }

// DirWatched reports whether one root-relative directory holds a live watch
// registration.
func (r *watcherRegistry) DirWatched(root, dir string) bool {
	if r == nil {
		return false
	}
	key := canonicalDir(root)
	if key == "" {
		return false
	}
	target := watchTarget(key, dir)
	if target == "" {
		return false
	}
	r.mu.Lock()
	w := r.byDir[key]
	r.mu.Unlock()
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

// Ensure starts watching projectDir if not already.
func (r *watcherRegistry) Ensure(ctx context.Context, projectDir string) {
	if r == nil {
		return
	}
	key, err := filepath.Abs(strings.TrimSpace(projectDir))
	if err != nil || key == "" {
		return
	}
	if info, err := os.Stat(key); err != nil || !info.IsDir() {
		return
	}
	if sourcescope.ObservedOnDemand(key) {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	if existing, ok := r.byDir[key]; ok {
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
		if r.replacing == nil {
			r.replacing = map[string]*replacementFence{}
		}
		fence := &replacementFence{}
		r.replacing[key] = fence
		r.mu.Unlock()
		existing.close()
		r.mu.Lock()
		if r.replacing[key] == fence {
			delete(r.replacing, key)
		}
		// A concurrent CloseRoot retires fence, invalidating this replacement.
		if r.closed || fence.retired || r.byDir[key] != nil {
			r.mu.Unlock()
			return
		}
	}
	if r.repositories == nil {
		r.repositories = newRepositoryWatches(r.maxDirs, r.budget, &r.work)
	}
	w, err := newWorktreeWatcher(key, r.maxDirs, r.budget, r.repositories)
	if err != nil {
		r.mu.Unlock()
		if !errors.Is(err, descriptors.ErrCapacity) && !errors.Is(err, syscall.ENOSPC) {
			slog.WarnContext(ctx, "worktree watch could not start", "root_hash", observability.OpaqueRootHash(key), "error_class", watchErrorClass(err))
		}
		return
	}
	w.startup.begin()
	r.incarnationSeq++
	w.incarnation = r.incarnationSeq
	if r.credConsumers[key] > 0 {
		w.cred.registered = true
		w.cred.appliedGen = r.credRegGen[key]
		if _, ok := w.watched[key]; ok {
			if w.watchOwners == nil {
				w.watchOwners = map[string]watchConsumers{}
			}
			w.watchOwners[key] = w.consumersOfLocked(key) | watchConsumerCredential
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
	r.mu.Unlock()
	// Observers ask the registry about the watch, and callers may hold locks that
	// observers take, so the root's loop delivers what joining found.
	changes := w.refs.follow(loopCtx)
	// Reserve the exact opening epoch before returning so concurrent callers
	// never sample a later CurrentEpoch or take a cut before the opening cut.
	initial, reserved := w.debounce.NotifyOpeningResync(loopCtx, key, w.incarnation)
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
	go func() {
		defer finish()
		deliver(loopCtx, changes)
		if initial != nil {
			w.loop(loopCtx, initial)
		}
	}()
}

// SeedExisting extends an already-active root watcher without creating one if
// the root has been closed or retired.
func (r *watcherRegistry) SeedExisting(ctx context.Context, root string, directories []WatchDirectory) {
	if r == nil {
		return
	}
	key, err := filepath.Abs(strings.TrimSpace(root))
	if err != nil || key == "" {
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
		rel, err := filepath.Rel(key, directory.Path)
		if err == nil {
			if boundary := firstBoundaryRoot(w.scope, filepath.ToSlash(rel)); boundary != "" {
				uniqueBoundaries[boundary] = struct{}{}
				continue
			}
		}
		filtered = append(filtered, directory)
	}
	w.mu.Lock()
	w.policyUnwatched = len(uniqueBoundaries)
	w.mu.Unlock()
	eligible := watchOrder(key, filtered)
	// An empty catalog cannot resolve an existing coverage shortfall.
	if len(eligible) == 0 {
		return
	}
	missing := 0
	// The root is excluded from eligible; retry it with its live descriptor cost.
	if w.addMeasuredDir(key) != addRegistered {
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
	r.closed = true
	r.work.Seal()
	for k, fence := range r.replacing {
		fence.retired = true
		delete(r.replacing, k)
	}
	open := r.byDir
	r.byDir = map[string]*worktreeWatcher{}
	r.mu.Unlock()
	for _, w := range open {
		w.close()
	}
}

// CloseRoot releases one root's watcher and descriptor budget.
func (r *watcherRegistry) CloseRoot(root string) {
	if r == nil {
		return
	}
	key := canonicalDir(root)
	if key == "" {
		return
	}
	r.mu.Lock()
	if fence := r.replacing[key]; fence != nil {
		fence.retired = true
		delete(r.replacing, key)
	}
	w := r.byDir[key]
	delete(r.byDir, key)
	r.mu.Unlock()
	if w != nil {
		w.close()
	}
}

// CloseRoot releases one process-wide root watcher without joining its callbacks.
func CloseRoot(root string) { processWatchers().CloseRoot(root) }
