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
	// fences tracks only currently in-flight Ensure openings and replacements
	// keyed by canonical root; entries are removed on completion or CloseRoot so
	// closed paths never accumulate in memory.
	fences      map[string]map[*watchFence]struct{}
	attachments *attachmentRegistry
	maxDirs     int
	// budget is process-wide: one descriptor pool for every worktree watcher.
	budget         *descriptors.WatchRegistrations
	repositories   *repositoryWatches
	incarnationSeq uint64
	closed         bool
	work           workscope.Group
	debounce       *debouncer
}

// newWatcherRegistryWithAttachments returns an empty registry that answers
// attachment questions from attachments.
func newWatcherRegistryWithAttachments(attachments *attachmentRegistry) *watcherRegistry {
	if attachments == nil {
		attachments = &attachmentRegistry{}
	}
	return &watcherRegistry{
		byDir:       map[string]*worktreeWatcher{},
		fences:      map[string]map[*watchFence]struct{}{},
		attachments: attachments,
		maxDirs:     descriptors.MaxWatchDirectories,
		budget:      descriptors.NewWatchRegistrations(descriptors.MaxWatchDirectories),
		debounce:    newDebouncer(DefaultDebounce),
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

// CoverageRevalidationInterval bounds how long a change no event reported may
// stay unseen. A consumer whose root coverage is not proven trusts events for
// this long after its last walk, then walks again. Every disk-backed consumer
// of a root shares this one interval.
const CoverageRevalidationInterval = 15 * time.Minute

// WatchCoverage describes watcher completeness for one root. An equal epoch
// proves that no file changed only when Complete is true. It says nothing about
// Git state: CompareUnwatchedGit reports what changed there without an event.
type WatchCoverage struct {
	Root     string
	Watching bool
	Watched  int
	// Truncated counts unregistered directories.
	Truncated int
	// PolicyUnwatched counts lazy boundary roots, not unknown missing registrations.
	PolicyUnwatched int
	Complete        bool
	// Proven means coverage is complete and the platform either delivers every
	// change or says that it dropped some. macOS drops changes without a word.
	Proven bool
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

// Continuity identifies the continuous watch stream observed by c.
func (c WatchCoverage) Continuity() uint64 { return c.Incarnation }

// SameContinuity reports whether c and other belong to the same uninterrupted
// watch stream.
func (c WatchCoverage) SameContinuity(other WatchCoverage) bool {
	return c.Incarnation != 0 && c.Incarnation == other.Incarnation && c.Overflows == other.Overflows && !c.Faulted && !other.Faulted
}

// RevalidationDue reports whether a consumer that last read the whole root from
// disk at read has to read it again. A proven watch reports every later change;
// any other vouches for CoverageRevalidationInterval.
func (c WatchCoverage) RevalidationDue(read, now time.Time) bool {
	if c.Proven {
		return false
	}
	age := now.Sub(read)
	return read.IsZero() || age < 0 || age >= CoverageRevalidationInterval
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

// CompareUnwatchedGit compares the Git files that have no watch or could not be
// read, for root and every watched root below it, and reports what changed. A
// reader of Git state calls it first: status is read for the top of a repository,
// and the roots below have nothing that tells them about a .git entry above.
func CompareUnwatchedGit(ctx context.Context, root string) {
	processWatchers().compareUnwatchedGit(ctx, root)
}

func (r *watcherRegistry) compareUnwatchedGit(ctx context.Context, root string) {
	top := canonicalDir(root)
	var roots []*refObserver
	r.mu.Lock()
	for dir, w := range r.byDir {
		if top != "" && pathWithin(top, dir) {
			roots = append(roots, &w.refs)
		}
	}
	r.mu.Unlock()
	compareUnwatched(ctx, slices.DeleteFunc(roots, (*refObserver).complete))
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
	if strings.TrimSpace(dir) == "" || dir == "." {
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
	if err := r.ensure(ctx, projectDir, false); err != nil && ctx.Err() == nil {
		// The root stays released, so the next caller asks again.
		slog.WarnContext(ctx, "released root is not watched because its attachment could not be read", "root_hash", observability.OpaqueRootHash(canonicalDir(projectDir)), "err", err)
	}
}

// ensure fails only when it could not tell whether the root is attached.
func (r *watcherRegistry) ensure(ctx context.Context, projectDir string, requireAttached bool) error {
	if r == nil {
		return nil
	}
	key, ok := watchableRoot(projectDir)
	if !ok {
		return nil
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	if existing, ok := r.byDir[key]; ok {
		r.mu.Unlock()
		existing.waitOpeningReservation(ctx)
		if !existing.needsRebind() {
			return nil
		}
		r.mu.Lock()
		if r.closed || r.byDir[key] != existing {
			r.mu.Unlock()
			return nil
		}
		delete(r.byDir, key)
		fence := r.addFenceLocked(key)
		r.mu.Unlock()
		existing.close()
		r.mu.Lock()
		r.removeFenceLocked(key, fence)
		// A concurrent CloseRoot retires fence, invalidating this replacement.
		if r.closed || fence.retired || r.byDir[key] != nil {
			r.yieldToConcurrentWatchLocked(ctx, key)
			return nil
		}
	}
	if requireAttached || r.attachments.isReleased(key) {
		fence := r.addFenceLocked(key)
		r.mu.Unlock()
		allowed, err := attachedByAny(ctx, r.attachments.snapshot(), key)
		r.mu.Lock()
		r.removeFenceLocked(key, fence)
		if !allowed || r.closed || fence.retired || r.byDir[key] != nil {
			if r.closed || r.byDir[key] != nil {
				err = nil
			}
			r.yieldToConcurrentWatchLocked(ctx, key)
			return err
		}
		r.attachments.clearReleased(key)
	}
	r.openWatchLocked(ctx, key)
	return nil
}

// watchableRoot resolves projectDir to the folder a watch would observe.
func watchableRoot(projectDir string) (string, bool) {
	key, err := filepath.Abs(strings.TrimSpace(projectDir))
	if err != nil || key == "" {
		return "", false
	}
	info, err := os.Stat(key)
	if err != nil || !info.IsDir() || sourcescope.ObservedOnDemand(key) {
		return "", false
	}
	return key, true
}

// openWatchLocked starts the watch of key and releases r.mu. When
// it cannot start, the next caller tries again.
func (r *watcherRegistry) openWatchLocked(ctx context.Context, key string) {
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
	if r.debounce == nil {
		r.debounce = newDebouncer(DefaultDebounce)
	}
	w.debounce = r.debounce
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

// yieldToConcurrentWatchLocked releases r.mu and, when another caller opened
// key meanwhile, waits for that watch's opening like any later caller.
func (r *watcherRegistry) yieldToConcurrentWatchLocked(ctx context.Context, key string) {
	opened := r.byDir[key]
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
	for k := range r.fences {
		r.retireFencesLocked(k)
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
	r.retireFencesLocked(key)
	w := r.byDir[key]
	delete(r.byDir, key)
	r.mu.Unlock()
	if w != nil {
		w.close()
	}
}

// CloseRoot releases one process-wide root watcher without joining its callbacks.
func CloseRoot(root string) { processWatchers().CloseRoot(root) }

// firstBoundaryRoot returns the shallowest catalog boundary ancestor of rel
// (including rel itself), or "" when rel is not under a catalog boundary.
func firstBoundaryRoot(scope *sourcescope.Scope, rel string) string {
	if scope == nil {
		return ""
	}
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "." || rel == "" || rel == ".." || strings.HasPrefix(rel, "../") {
		return ""
	}
	segments := strings.Split(rel, "/")
	for i := range segments {
		prefix := strings.Join(segments[:i+1], "/")
		if scope.BoundaryDir(prefix) != "" {
			return prefix
		}
	}
	return ""
}
