package repochange

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/sourcescope"
)

var nextWatchContinuity atomic.Uint64

// droppedWindows records event windows the kernel dropped.
type droppedWindows struct {
	// open holds between a dropped window and the resync that closes it.
	open  bool
	count int
}

// watchCapacity records that the kernel refused the last registration for lack
// of per-user watch capacity, until a later registration succeeds.
type watchCapacity struct {
	reached  bool
	reported bool
}

type worktreeWatcher struct {
	root    string
	stream  uint64
	key     string
	watcher PlatformWatcher
	budget  *descriptors.WatchRegistrations
	maxDirs int
	// Recursive coverage comes from the root registration.
	recursive bool
	done      chan struct{}
	once      sync.Once

	// mu guards registration state.
	mu sync.Mutex
	// Registered costs prevent double-charging during reseeding.
	watched         map[string]int
	watchOwners     map[string]watchConsumers
	spent           int
	truncated       int
	policyUnwatched int
	cred            credentialWatchState
	lossEpoch       uint64
	incarnation     uint64
	scope           *sourcescope.Scope
	reported        bool
	faulted         bool
	closed          bool
	startup         watchStartup
	opened          Epoch
	overflow        droppedWindows
	watchLimit      watchCapacity
	streamErrors    uint64
	// rootInfo is the directory identity captured when the root bound; a stat
	// failure or identity change (e.g. unmounted volume) marks the watcher faulted.
	rootInfo os.FileInfo
	// A native removal can erase the root registration before a health check.
	rootWatchRemoved bool
	// vanished marks a watcher closed in place because its root disappeared;
	// it is the only closed watcher that rebinds.
	vanished bool
	// mountMissing detects when a root's backing mount has fallen back to an
	// underlying volume, whose directory must not be watched as the project.
	mountMissing func() bool
	refs         refObserver
	debounce     *debouncer
	loopContext  context.Context
	syncCh       chan chan SettleStatus
}

func newWorktreeWatcher(root string, maxDirs int, budget *descriptors.WatchRegistrations) (*worktreeWatcher, error) {
	cfg, err := sourcescope.DefaultConfig()
	if err != nil {
		return nil, err
	}
	fw, err := openPlatformWatcher(root)
	if err != nil {
		return nil, err
	}
	physicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		physicalRoot = root
	}
	rootInfo, _ := os.Stat(root)
	w := &worktreeWatcher{
		scope:       sourcescope.New(root, sourcescope.Options{Plane: cfg.Catalog}),
		root:        root,
		stream:      nextWatchContinuity.Add(1),
		key:         rootKey(root),
		watcher:     fw,
		budget:      budget,
		maxDirs:     maxDirs,
		recursive:   descriptors.RecursiveWatch,
		done:        make(chan struct{}),
		watched:     map[string]int{},
		watchOwners: map[string]watchConsumers{},
		rootInfo:    rootInfo,
		refs:        refObserver{root: root, physicalRoot: physicalRoot},
		syncCh:      make(chan chan SettleStatus),
	}
	w.mountMissing = watchMountOutage(physicalRoot)
	if w.addMeasuredDir(root) != addRegistered {
		w.setTruncated(1)
	}
	w.refs.arm(w.addRefDir)
	return w, nil
}

// Live entry counts bound descriptor cost before a catalog is available.
func (w *worktreeWatcher) addMeasuredDir(path string) addOutcome {
	return w.addMeasuredDirFor(path, watchConsumerCatalog)
}

func (w *worktreeWatcher) addRefDir(path string) addOutcome {
	return w.addMeasuredDirFor(path, watchConsumerRef)
}

func (w *worktreeWatcher) addMeasuredDirFor(path string, consumer watchConsumers) addOutcome {
	if !descriptors.WatchEntryDescriptors {
		return w.addDirFor(path, descriptors.DirectoryCost(0), consumer)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return addFailed
	}
	cost := descriptors.DirectoryCost(len(entries))
	if cost > descriptors.DirectoryCostCeiling() {
		return addExhausted
	}
	return w.addDirFor(path, cost, consumer)
}

// addOutcome distinguishes a rejected directory from exhausted capacity.
type addOutcome int

const (
	addRegistered addOutcome = iota
	// addFailed allows sibling registration to continue.
	addFailed
	// addExhausted stops registration.
	addExhausted
)

// addDir registers one directory against the shared budget. An already
// registered directory is a free no-op, so re-seeding stays idempotent. Under
// a recursive stream the registration carries no cost and no cap: the root
// already observes the directory, and registering it only names a git ref
// surface or a tree the stream must extend to.
func (w *worktreeWatcher) addDir(path string, cost int) addOutcome {
	return w.addDirFor(path, cost, watchConsumerCatalog)
}

func (w *worktreeWatcher) addDirFor(path string, cost int, consumer watchConsumers) addOutcome {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.watched[path]; ok {
		if w.watchOwners == nil {
			w.watchOwners = map[string]watchConsumers{}
		}
		w.watchOwners[path] = w.consumersOfLocked(path) | consumer
		return addRegistered
	}
	if w.recursive {
		cost = 0
	} else if len(w.watched) >= w.maxDirs || !w.budget.Take(cost) {
		return addExhausted
	}
	if err := w.watcher.Add(path); err != nil {
		w.budget.Give(cost)
		w.noteRegistrationFailureLocked(path, err)
		return addFailed
	}
	w.watchLimit.reached = false
	w.watched[path] = cost
	if w.watchOwners == nil {
		w.watchOwners = map[string]watchConsumers{}
	}
	w.watchOwners[path] = consumer
	w.spent += cost
	return addRegistered
}

// ENOSPC from a watch registration is the per-user watch limit, not disk
// space; the shortfall heals only when the limit is raised or watches free up.
func (w *worktreeWatcher) noteRegistrationFailureLocked(path string, err error) {
	if !errors.Is(err, syscall.ENOSPC) {
		return
	}
	w.watchLimit.reached = true
	if w.watchLimit.reported {
		return
	}
	w.watchLimit.reported = true
	slog.Debug("watch coverage will refresh on the next inventory pass", "watched_dirs", len(w.watched))
}

// repriceDir keeps the budget aligned with kqueue as entries appear and
// disappear. If a directory becomes too wide or the process budget is spent,
// its watch is dropped and the polling path becomes authoritative.
func (w *worktreeWatcher) repriceDir(path string, cost int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	// A recursive stream prices nothing: the directory stays covered whether or
	// not it was ever registered, and however wide it grows.
	if w.recursive {
		return true
	}
	previous, ok := w.watched[path]
	if !ok {
		return false
	}
	delta := cost - previous
	if cost > descriptors.DirectoryCostCeiling() || (delta > 0 && !w.budget.Take(delta)) {
		owners := w.consumersOfLocked(path)
		_ = w.watcher.Remove(path)
		delete(w.watched, path)
		delete(w.watchOwners, path)
		w.cred.deleteWatchedInfo(path)
		w.refs.forget(path)
		w.spent -= previous
		w.budget.Give(previous)
		if owners&watchConsumerCredential != 0 {
			w.recordCredExhaustedLocked(path, true)
		}
		return false
	}
	if delta < 0 {
		w.budget.Give(-delta)
	}
	w.watched[path] = cost
	w.spent += delta
	return true
}

// forgetRemovedTree returns accounting for watches the kernel discarded when
// a directory was removed or renamed out of the tree.
func (w *worktreeWatcher) forgetRemovedTree(path string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	prefix := path + string(os.PathSeparator)
	for watched, cost := range w.watched {
		if watched != path && !strings.HasPrefix(watched, prefix) {
			continue
		}
		w.removeWatchLocked(watched, cost)
	}
	w.cred.forgetTree(path, prefix)
}

// removeWatchLocked drops one physical watch and returns its descriptor cost.
func (w *worktreeWatcher) removeWatchLocked(watched string, cost int) {
	_ = w.watcher.Remove(watched)
	delete(w.watched, watched)
	delete(w.watchOwners, watched)
	w.cred.deleteWatchedInfo(watched)
	w.refs.forget(watched)
	w.spent -= cost
	w.budget.Give(cost)
	if watched == w.root {
		w.rootWatchRemoved = true
	}
}

// Zero truncation clears the shortfall and re-arms its warning.
func (w *worktreeWatcher) setTruncated(missing int) {
	w.mu.Lock()
	// A newly covered directory may have changed during truncation. Even
	// clients that missed the entire interruption must discard their proof.
	if missing == 0 && w.truncated != 0 {
		w.stream = nextWatchContinuity.Add(1)
	}
	w.truncated = missing
	if missing == 0 {
		w.reported = false
	}
	w.mu.Unlock()
	w.reportCoverage()
}

// noteUnwatchedDir counts one newly discovered directory that could not be
// registered; the next seed pass recomputes the exact shortfall.
func (w *worktreeWatcher) noteUnwatchedDir() {
	w.mu.Lock()
	w.truncated++
	w.mu.Unlock()
	w.reportCoverage()
}

func (w *worktreeWatcher) coverage() WatchCoverage {
	healthy := w.verifyRootHealth()
	w.mu.Lock()
	defer w.mu.Unlock()
	coverage := w.coverageLocked()
	coverage.Complete = healthy && coverage.Complete
	return coverage
}

// verifyRootHealth detects root outages (missing root directory, mountpoint
// identity change, or dropped root registration) and transitions the watcher
// into its faulted state with a bare resync. Closed watchers suppress late
// health transitions and notifications.
func (w *worktreeWatcher) verifyRootHealth() bool {
	if w == nil || w.root == "" {
		return true
	}
	w.mu.Lock()
	if w.closed || w.faulted {
		w.mu.Unlock()
		return false
	}
	_, watched := w.watched[w.root]
	rootWatchRemoved := w.rootWatchRemoved
	rootInfo := w.rootInfo
	w.mu.Unlock()
	if !watched && !rootWatchRemoved && rootInfo == nil {
		return true
	}
	watchLost := rootWatchRemoved || (watched && w.watcher != nil && !w.watcher.HasWatch(w.root))
	currentInfo, statErr := os.Stat(w.physicalDir())
	rootMissing := statErr != nil || !currentInfo.IsDir()
	identityChanged := !rootMissing && rootInfo != nil && !os.SameFile(rootInfo, currentInfo)
	if !watchLost && !rootMissing && !identityChanged {
		return true
	}
	transitioned := false
	w.mu.Lock()
	if !w.closed && !w.faulted {
		w.faulted = true
		w.lossEpoch++
		transitioned = true
		w.vanished = rootMissing
	}
	w.mu.Unlock()
	if transitioned {
		slog.Warn("worktree watcher root unavailable or unmounted",
			"root_hash", observability.OpaqueRootHash(w.root), "watch_lost", watchLost, "root_missing", rootMissing, "identity_changed", identityChanged)
		w.notifyResync()
		if rootMissing {
			// A vanished root keeps its faulted registry entry but releases its
			// native streams and budget; Ensure rebinds once the folder returns.
			// The loop may be the caller, and closing waits on its stream.
			go w.close()
		}
	}
	return false
}

// needsRebind reports whether an existing root watcher has lost coverage and
// the root directory is now available to bind a fresh stream.
func (w *worktreeWatcher) needsRebind() bool {
	if w == nil || w.root == "" {
		return false
	}
	w.mu.Lock()
	closed, vanished := w.closed, w.vanished
	alreadyFaulted := w.faulted
	mountMissing := w.mountMissing
	rootInfo := w.rootInfo
	rootWatchRemoved := w.rootWatchRemoved
	_, watched := w.watched[w.root]
	w.mu.Unlock()

	currentInfo, statErr := os.Stat(w.physicalDir())
	if statErr != nil || !currentInfo.IsDir() {
		w.verifyRootHealth()
		return false
	}
	if closed {
		return vanished && (mountMissing == nil || !mountMissing())
	}
	watchLost := rootWatchRemoved || (watched && w.watcher != nil && !w.watcher.HasWatch(w.root))
	identityChanged := rootInfo != nil && !os.SameFile(rootInfo, currentInfo)
	return (alreadyFaulted || watchLost || identityChanged) && (mountMissing == nil || !mountMissing())
}

// watchMountOutage compares mount topology only while recovering coverage. A
// fresh directory on the same volume is a valid replacement for a lost root.
func watchMountOutage(physicalRoot string) func() bool {
	mounted := watchMountPoint(physicalRoot)
	if mounted == "" || filepath.Dir(mounted) == mounted {
		return nil
	}
	underlying := watchMountPoint(filepath.Dir(mounted))
	return func() bool {
		physical, err := filepath.EvalSymlinks(physicalRoot)
		if err != nil {
			return true
		}
		return mountFellBack(mounted, underlying, watchMountPoint(physical))
	}
}

// A mount path that fell back to a containing mount is still unmounted.
// Firmlinks can put the underlying mount outside the path's lexical ancestry.
func mountFellBack(original, underlying, current string) bool {
	switch current {
	case original:
		return false
	case "", underlying:
		return true
	}
	rel, err := filepath.Rel(current, original)
	return err == nil && rel != "." && filepath.IsLocal(rel)
}

func watchMountPoint(physicalRoot string) string {
	file, err := os.OpenFile(physicalRoot, fspath.DirectoryOpenFlags, 0)
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()
	volume, err := fseffect.VolumeOf(file, physicalRoot)
	if err != nil || !filepath.IsAbs(volume.Target) {
		return ""
	}
	return filepath.Clean(volume.Target)
}

// physicalDir returns the real watched folder independent of whichever alias
// opened the watch first.
func (w *worktreeWatcher) physicalDir() string {
	if w.key != "" {
		return w.key
	}
	return w.root
}

// notifyDir returns the ProjectDir to publish for this watcher. While w.root
// still resolves to w.key, it preserves the caller's spelling; if an alias was
// removed or retargeted to a different physical directory, it falls back to
// w.key so events from the watched tree are never attributed to the new target.
func (w *worktreeWatcher) notifyDir() string {
	if w.key == "" || w.root == w.key {
		return w.root
	}
	if rootKey(w.root) == w.key {
		return w.root
	}
	return w.key
}

func (w *worktreeWatcher) notifyResync() {
	dir := w.notifyDir()
	if w.debounce != nil {
		w.debounce.NotifyWorktreeChanges(w.loopContext, dir, []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, SourceWatcher)
		return
	}
	Notify(w.loopContext, Event{
		ProjectDir: dir, Kind: WorktreeChanged,
		Changes: []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, Source: SourceWatcher,
	})
}

// watchesDir reports whether writes in one absolute directory reach the epoch.
// A recursive root stream covers every directory beneath it except the ones
// whose events the loop drops; elsewhere only a live registration counts.
func (w *worktreeWatcher) watchesDir(path string) bool {
	if w == nil {
		return false
	}
	if w.scope != nil {
		rel, err := filepath.Rel(w.root, path)
		if err == nil && w.scope.BoundaryPath(filepath.ToSlash(rel), true) != "" {
			return false
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.recursive {
		if _, ok := w.watched[w.root]; !ok {
			return false
		}
		return w.coveredByRootLocked(path)
	}
	_, ok := w.watched[path]
	return ok && w.consumersOfLocked(path)&watchConsumerCatalog != 0
}

// coveredByRootLocked reports whether path lies under the recursive stream.
func (w *worktreeWatcher) coveredByRootLocked(path string) bool {
	if path == w.root {
		return true
	}
	rel, err := filepath.Rel(w.root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return false
	}
	return true
}

func (w *worktreeWatcher) isStarting() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.startup.starting
}

func (w *worktreeWatcher) coverageLocked() WatchCoverage {
	return WatchCoverage{
		Root: w.root, Watching: true, Watched: len(w.watched),
		Truncated: w.truncated, PolicyUnwatched: w.policyUnwatched,
		Complete:  !w.closed && w.truncated == 0 && !w.startup.starting && !w.startup.openingPending && !w.faulted && !w.overflow.open,
		Recursive: w.recursive, Faulted: w.faulted, Overflows: w.overflow.count, WatchLimit: w.watchLimit.reached,
		Incarnation: w.incarnation, Opened: w.opened, stream: w.stream,
	}
}

// reportCoverage logs the first coverage shortfall for a root.
func (w *worktreeWatcher) reportCoverage() {
	w.mu.Lock()
	warn := w.truncated > 0 && !w.reported
	if warn {
		w.reported = true
	}
	current := w.coverageLocked()
	w.mu.Unlock()
	if warn {
		slog.Warn("worktree watch is truncated; the epoch cannot see every write",
			"root_hash", observability.OpaqueRootHash(w.root), "watched_dirs", current.Watched, "unwatched_dirs", current.Truncated)
	}
}

func (w *worktreeWatcher) loop(ctx context.Context, initial <-chan struct{}) {
	for {
		select {
		case <-w.done:
			return
		case <-initial:
			initial = nil
			w.mu.Lock()
			ready := w.startup.finish()
			w.mu.Unlock()
			if ready != nil {
				close(ready)
			}
		case ev, ok := <-w.watcher.EventChannel():
			if !ok {
				return
			}
			w.handleWatcherEvent(ctx, ev)
		case err, ok := <-w.watcher.ErrorChannel():
			if !ok {
				return
			}
			w.handleWatcherError(ctx, err)
		case _, ok := <-w.watcher.ResyncChannel():
			if !ok {
				return
			}
			w.bumpLossEpoch()
			w.debounce.NotifyWorktreeChanges(ctx, w.notifyDir(), []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, SourceWatcher)
			w.refs.reconcile(ctx, w.addRefDir)
		case ack := <-w.syncCh:
			status := w.drainPending(ctx)
			ack <- status
			if status == SettleUnsettled {
				return
			}
		}
	}
}

func (w *worktreeWatcher) handleWatcherError(ctx context.Context, err error) {
	overflow := errors.Is(err, fsnotify.ErrEventOverflow)
	w.mu.Lock()
	w.streamErrors++
	w.lossEpoch++
	if !overflow {
		w.faulted = true
	}
	w.mu.Unlock()
	if overflow {
		w.recoverOverflow(ctx)
		return
	}
	slog.WarnContext(ctx, "worktree watcher coverage interrupted", "root_hash", observability.OpaqueRootHash(w.root), "error_class", watchErrorClass(err))
	w.debounce.NotifyWorktreeChangesWithCause(ctx, w.notifyDir(), []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, SourceWatcher, CauseWatcherDrop)
	w.refs.reconcile(ctx, w.addRefDir)
}

func watchErrorClass(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, fsnotify.ErrEventOverflow):
		return "event_overflow"
	case errors.Is(err, os.ErrNotExist):
		return "not_exist"
	case errors.Is(err, os.ErrPermission):
		return "permission_denied"
	case errors.Is(err, syscall.EMFILE), errors.Is(err, syscall.ENFILE):
		return "fd_limit"
	case errors.Is(err, syscall.ENOSPC):
		return "watch_limit"
	case errors.Is(err, syscall.ENOTDIR):
		return "not_dir"
	default:
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return "path_error"
		}
		var errno syscall.Errno
		if errors.As(err, &errno) {
			return "syscall_error"
		}
		return "watcher_error"
	}
}

func (w *worktreeWatcher) handleWatcherEvent(ctx context.Context, ev fsnotify.Event) {
	// Permission changes can make previously unreadable paths discoverable.
	if ev.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Remove|fsnotify.Rename|fsnotify.Chmod) == 0 {
		return
	}
	if ev.Name == w.root && ev.Op == fsnotify.Write {
		return
	}
	if ev.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
		// A recursive stream can replay a rename from before this binding.
		// Keep the registration if the root still has its captured identity.
		if ev.Name == w.root && w.recursive && w.verifyRootHealth() {
			return
		}
		w.forgetRemovedTree(ev.Name)
		if ev.Name == w.root && !w.verifyRootHealth() {
			return
		}
	}
	parent := filepath.Dir(ev.Name)
	if descriptors.WatchEntryDescriptors && ev.Op&(fsnotify.Create|fsnotify.Remove|fsnotify.Rename) != 0 && w.watchesDir(parent) {
		entries, err := os.ReadDir(parent)
		if err == nil {
			if !w.repriceDir(parent, descriptors.DirectoryCost(len(entries))) {
				w.noteUnwatchedDir()
			}
		}
	}
	if w.refs.contains(ev.Name) {
		w.refs.observe(ctx, ev, w.addRefDir)
	}
	rel, err := filepath.Rel(w.root, ev.Name)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return
	}
	relSlash := filepath.ToSlash(rel)
	if filepath.Base(relSlash) == ".git" && filepath.Dir(relSlash) != "." && ev.Op&(fsnotify.Create|fsnotify.Remove|fsnotify.Rename) != 0 {
		checkout := filepath.ToSlash(filepath.Dir(relSlash))
		w.releaseSubtreeFor(filepath.Join(w.root, filepath.FromSlash(checkout)), watchConsumerCatalog)
		w.debounce.NotifyWorktreeChanges(ctx, w.notifyDir(), []WorktreeChange{{Path: checkout, Kind: WorktreeChangeStructural}}, SourceWatcher)
		return
	}
	if w.scope.BoundaryPath(relSlash, false) != "" {
		w.handleCredentialBoundaryEvent(ctx, ev, relSlash)
		return
	}
	// A symlink is an entry of its parent; the tree it points at is
	// outside the watched geometry, as it is for the catalog.
	info, statErr := os.Lstat(ev.Name)
	isDir := statErr == nil && info.IsDir()
	if ev.Op&fsnotify.Create != 0 && isDir && relSlash == ".git" {
		// A repository appeared under a watched root; start watching
		// its ref surfaces.
		w.refs.arm(w.addRefDir)
	}
	if ev.Op&fsnotify.Create != 0 && isDir && !w.recursive {
		if w.scope.BoundaryDir(relSlash) == "" && !w.isWatchedBy(ev.Name, watchConsumerCatalog) {
			changes, boundaryDirs := w.adoptCreatedTreeWithBoundaries(ev.Name, relSlash)
			if w.isCredentialRegistered() {
				for _, bd := range boundaryDirs {
					credChanges := w.adoptCredentialTree(bd.abs, bd.rel)
					if len(credChanges) > 0 && credChanges[0].Path == "." && credChanges[0].Kind == WorktreeChangeResync && w.cred.debounce != nil {
						w.cred.debounce.NotifyWorktreeChanges(ctx, w.notifyDir(), credChanges, SourceWatcher)
					}
				}
			}
			w.debounce.NotifyWorktreeChanges(ctx, w.notifyDir(), changes, SourceWatcher)
			return
		}
		if w.scope.BoundaryDir(relSlash) != "" && w.isCredentialRegistered() && !w.credentialExcluded(relSlash) && !w.isWatchedBy(ev.Name, watchConsumerCredential) {
			credChanges := w.adoptCredentialTree(ev.Name, relSlash)
			if len(credChanges) > 0 && credChanges[0].Path == "." && credChanges[0].Kind == WorktreeChangeResync && w.cred.debounce != nil {
				w.cred.debounce.NotifyWorktreeChanges(ctx, w.notifyDir(), credChanges, SourceWatcher)
			}
		}
	}
	w.debounce.NotifyWorktreeChanges(ctx, w.notifyDir(), []WorktreeChange{{Path: relSlash, Kind: classifyWatcherChange(ev.Op, isDir, statErr)}}, SourceWatcher)
}

// recoverOverflow closes a dropped-event window. The stream itself stays
// valid after the kernel reports an overflow, so one synchronous resync
// advances the epoch past the lost events and every observer rescans; the
// window counts as incomplete only until that delivery returns.
func (w *worktreeWatcher) recoverOverflow(ctx context.Context) {
	w.mu.Lock()
	w.overflow.open = true
	w.overflow.count++
	count := w.overflow.count
	w.mu.Unlock()
	slog.WarnContext(ctx, "worktree watcher event queue overflowed; rescanning the root", "root_hash", observability.OpaqueRootHash(w.root), "overflows", count)
	Notify(ctx, Event{ProjectDir: w.notifyDir(), Kind: WorktreeChanged, Changes: []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, Source: SourceWatcher, ProducerCause: CauseWatcherOverflow})
	w.refs.reconcile(ctx, w.addRefDir)
	w.mu.Lock()
	w.overflow.open = false
	w.mu.Unlock()
}

func classifyWatcherChange(op fsnotify.Op, isDir bool, statErr error) WorktreeChangeKind {
	if op&(fsnotify.Create|fsnotify.Remove|fsnotify.Rename|fsnotify.Chmod) != 0 {
		return WorktreeChangeStructural
	}
	if op&fsnotify.Write != 0 {
		if statErr != nil {
			return WorktreeChangeUnknown
		}
		if isDir {
			return WorktreeChangeStructural
		}
		return WorktreeChangeContent
	}
	return WorktreeChangeUnknown
}

func (w *worktreeWatcher) close() {
	w.once.Do(func() {
		w.mu.Lock()
		w.closed = true
		openingReady := w.startup.finishOpening()
		ready := w.startup.finish()
		w.mu.Unlock()
		if openingReady != nil {
			close(openingReady)
		}
		if ready != nil {
			close(ready)
		}
		w.refs.close()
		if w.watcher != nil {
			_ = w.watcher.Close()
		}
		close(w.done)
		w.mu.Lock()
		spent := w.spent
		w.spent = 0
		w.watched = map[string]int{}
		w.watchOwners = map[string]watchConsumers{}
		w.cred.clearAll()
		w.mu.Unlock()
		if w.budget != nil {
			w.budget.Give(spent)
		}
	})
}
