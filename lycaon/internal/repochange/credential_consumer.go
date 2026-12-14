package repochange

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/sourcescope"
)

type watchConsumers uint8

const (
	watchConsumerCatalog watchConsumers = 1 << iota
	watchConsumerCredential
	watchConsumerRef
)

// credentialWatchState tracks credential-consumer registration, shortfall
// accounting, and debounced delivery for one worktreeWatcher.
type credentialWatchState struct {
	lifecycleMu       sync.Mutex
	appliedGen        uint64
	registered        bool
	exhausted         map[string]struct{}
	exhaustedOverflow int
	failed            map[string]struct{}
	failedOverflow    int
	seedSeq           uint64
	seedActive        uint64
	seedFailed        bool
	debounce          *debouncer
	watchedInfo       map[string]os.FileInfo
	// Test-only hook invoked just before releasing watches during unregister.
	beforeReleaseHook func()
}

func (s *credentialWatchState) setWatchedInfo(path string, info os.FileInfo) {
	if info == nil {
		return
	}
	if s.watchedInfo == nil {
		s.watchedInfo = map[string]os.FileInfo{}
	}
	s.watchedInfo[path] = info
}

func (s *credentialWatchState) deleteWatchedInfo(path string) {
	delete(s.watchedInfo, path)
}

func (s *credentialWatchState) clearAll() {
	clear(s.exhausted)
	s.exhaustedOverflow = 0
	clear(s.failed)
	s.failedOverflow = 0
}

func (s *credentialWatchState) forgetTree(path, prefix string) {
	for missing := range s.exhausted {
		if missing == path || strings.HasPrefix(missing, prefix) {
			delete(s.exhausted, missing)
		}
	}
	for missing := range s.failed {
		if missing == path || strings.HasPrefix(missing, prefix) {
			delete(s.failed, missing)
		}
	}
	for watched := range s.watchedInfo {
		if watched == path || strings.HasPrefix(watched, prefix) {
			delete(s.watchedInfo, watched)
		}
	}
}

// maxTrackedCredMissing bounds per-watcher missing-path bookkeeping while
// preserving exact shortfall counts via credMissingOverflow.
const maxTrackedCredMissing = 8192

// watchStartup tracks whether a bound watcher is still reserving its opening
// cut or waiting for its opening resync publication to finish.
type watchStartup struct {
	starting       bool
	ready          chan struct{}
	openingPending bool
	openingReady   chan struct{}
}

func (s *watchStartup) begin() {
	s.starting = true
	s.ready = make(chan struct{})
	s.openingPending = true
	s.openingReady = make(chan struct{})
}

func (s *watchStartup) finishOpening() chan struct{} {
	s.openingPending = false
	ch := s.openingReady
	s.openingReady = nil
	return ch
}

func (s *watchStartup) finish() chan struct{} {
	s.starting = false
	ch := s.ready
	s.ready = nil
	return ch
}

func (w *worktreeWatcher) waitOpeningReservation(ctx context.Context) bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	ready := w.startup.openingReady
	opened := w.opened
	closed := w.closed
	w.mu.Unlock()
	if closed {
		return false
	}
	if ready == nil {
		return opened.Value != 0
	}
	select {
	case <-ready:
	case <-w.done:
		return false
	case <-ctx.Done():
		return false
	}
	w.mu.Lock()
	ok := !w.closed && w.opened.Value != 0
	w.mu.Unlock()
	return ok
}

// CredentialWatchCoverage describes watcher completeness for the credential
// consumer on one root, independent of catalog BoundaryPath exclusions.
type CredentialWatchCoverage struct {
	Root       string
	Watching   bool
	Registered bool
	Starting   bool
	// Ready is non-nil while Starting is true and closes once the watcher
	// event loop is operational (or the watcher closes).
	Ready              <-chan struct{}
	Recursive          bool
	Watched            int
	Truncated          int
	RegistrationFailed bool
	Complete           bool
	Faulted            bool
	Overflowed         bool
	Overflows          int
	WatchLimit         bool
	// StableIncomplete is true when coverage is incomplete solely due to a
	// stable capacity/registration limit on a live, non-faulted stream with no
	// non-capacity registration failures.
	StableIncomplete bool
	// LossEpoch advances whenever a new coverage loss occurs (fault, overflow,
	// root outage, or newly failed live registration).
	LossEpoch   uint64
	Incarnation uint64
	Opened      Epoch
}

// RegisterCredentialRoot registers a credential consumer on root, binding the
// single shared OS watcher stream when eligible, and returns an idempotent
// unregister function that releases credential-only physical watches after the
// last credential consumer detaches.
func RegisterCredentialRoot(ctx context.Context, root string) func() {
	return processWatchers().RegisterCredentialRoot(ctx, root)
}

// CredentialCoverage reports one root's credential-consumer watch coverage.
func CredentialCoverage(root string) CredentialWatchCoverage {
	return processWatchers().CredentialCoverage(root)
}

// SeedCredentialWatch registers credential-eligible directories on an already
// active root watcher without touching catalog PolicyUnwatched or catalog
// Truncated accounting.
func SeedCredentialWatch(ctx context.Context, root string, directories []WatchDirectory) {
	processWatchers().SeedCredential(ctx, root, directories)
}

// BeginCredentialSeed starts a full-pass credential seed reconciliation token.
func BeginCredentialSeed(root string) uint64 {
	return processWatchers().BeginCredentialSeed(root)
}

// EndCredentialSeed reconciles any stale shortfall entries if the full pass
// completed without any registration failures.
func EndCredentialSeed(root string, token uint64) {
	processWatchers().EndCredentialSeed(root, token)
}

// RegisterCredentialRoot is the instance form of RegisterCredentialRoot.
func (r *watcherRegistry) RegisterCredentialRoot(ctx context.Context, root string) func() {
	if r == nil {
		return func() {}
	}
	key, err := filepath.Abs(strings.TrimSpace(root))
	if err != nil || key == "" {
		return func() {}
	}
	if info, err := os.Stat(key); err != nil || !info.IsDir() {
		return func() {}
	}
	if sourcescope.ObservedOnDemand(key) {
		return func() {}
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return func() {}
	}
	if r.credConsumers == nil {
		r.credConsumers = map[string]int{}
	}
	if r.credRegGen == nil {
		r.credRegGen = map[string]uint64{}
	}
	r.credConsumers[key]++
	r.credRegGen[key]++
	regGen := r.credRegGen[key]
	w := r.byDir[key]
	r.mu.Unlock()

	if w == nil || w.needsRebind() {
		r.Ensure(ctx, key)
	} else {
		w.waitOpeningReservation(ctx)
	}
	r.mu.Lock()
	w = r.byDir[key]
	currentGen := r.credRegGen[key]
	active := r.credConsumers[key] > 0
	r.mu.Unlock()
	if w != nil && active && currentGen >= regGen {
		w.applyCredentialRegistration(regGen, true)
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			if r.credConsumers[key] > 0 {
				r.credConsumers[key]--
			}
			remaining := r.credConsumers[key]
			var unregGen uint64
			if remaining == 0 {
				delete(r.credConsumers, key)
				if r.credRegGen == nil {
					r.credRegGen = map[string]uint64{}
				}
				r.credRegGen[key]++
				unregGen = r.credRegGen[key]
			}
			w := r.byDir[key]
			r.mu.Unlock()
			if remaining == 0 && w != nil {
				w.applyCredentialRegistration(unregGen, false)
			}
		})
	}
}

// CredentialCoverage is the instance form of CredentialCoverage.
func (r *watcherRegistry) CredentialCoverage(root string) CredentialWatchCoverage {
	key := canonicalDir(root)
	out := CredentialWatchCoverage{Root: key}
	if r == nil || key == "" {
		return out
	}
	r.mu.Lock()
	w := r.byDir[key]
	registered := r.credConsumers[key] > 0
	r.mu.Unlock()
	if w == nil {
		out.Registered = registered
		return out
	}
	return w.credentialCoverage()
}

// BeginCredentialSeed starts a full-pass credential seed reconciliation token.
func (r *watcherRegistry) BeginCredentialSeed(root string) uint64 {
	if r == nil {
		return 0
	}
	key := canonicalDir(root)
	r.mu.Lock()
	w := r.byDir[key]
	r.mu.Unlock()
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cred.seedSeq++
	w.cred.seedActive = w.cred.seedSeq
	w.cred.seedFailed = false
	return w.cred.seedSeq
}

// EndCredentialSeed clears stale shortfall bookkeeping only when the matching
// full seed pass experienced zero registration failures.
func (r *watcherRegistry) EndCredentialSeed(root string, token uint64) {
	if r == nil || token == 0 {
		return
	}
	key := canonicalDir(root)
	r.mu.Lock()
	w := r.byDir[key]
	r.mu.Unlock()
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cred.seedActive == token && !w.cred.seedFailed {
		w.cred.clearAll()
	}
}

// SeedCredential registers credential-eligible directories without altering
// catalog PolicyUnwatched or catalog Truncated state.
func (r *watcherRegistry) SeedCredential(ctx context.Context, root string, directories []WatchDirectory) {
	if r == nil || len(directories) == 0 {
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
	r.seedCredentialWatcher(key, w, directories)
}

func (r *watcherRegistry) seedCredentialWatcher(key string, w *worktreeWatcher, directories []WatchDirectory) {
	if sourcescope.ObservedOnDemand(key) {
		return
	}
	switch w.addMeasuredDirFor(key, watchConsumerCredential) {
	case addRegistered:
		w.clearCredMissing(key)
	case addExhausted:
		w.recordCredExhausted(key, false)
	default:
		w.recordCredFailed(key, false)
	}
	if w.recursive {
		return
	}
	rootHandle, err := os.OpenRoot(key)
	if err != nil {
		w.recordCredFailed(key, true)
		return
	}
	defer func() { _ = rootHandle.Close() }()

	filtered := make([]WatchDirectory, 0, len(directories))
	for _, directory := range directories {
		clean := filepath.Clean(directory.Path)
		if clean == key {
			continue
		}
		rel, err := filepath.Rel(key, clean)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		relSlash := filepath.ToSlash(rel)
		if isGitMetadataPath(relSlash) || IsPrivatePath(clean) {
			continue
		}
		if w.scope != nil && w.scope.InControlPlane(relSlash) {
			continue
		}
		filtered = append(filtered, WatchDirectory{Path: clean, EntryCount: directory.EntryCount})
	}
	eligible := watchOrder(key, filtered)
	for i, directory := range eligible {
		rel, relErr := filepath.Rel(key, directory.path)
		if relErr != nil {
			continue
		}
		relSlash := filepath.ToSlash(rel)
		dirFile, _, outcome := w.openAndAddAnchoredCredentialDir(rootHandle, directory.path, relSlash, descriptors.DirectoryCost(directory.entryCount), false)
		if dirFile != nil {
			_ = dirFile.Close()
		}
		switch outcome {
		case addRegistered:
			w.clearCredMissing(directory.path)
		case addFailed:
			w.recordCredFailed(directory.path, false)
		case addExhausted:
			for _, rest := range eligible[i:] {
				w.recordCredExhausted(rest.path, false)
			}
			return
		}
	}
}

// openAndAddAnchoredCredentialDir opens relSlash strictly once by stepping
// component-by-component through rootHandle without following symlinks, binds
// an identity-verified watch to that open descriptor, and rechecks the path
// against the same descriptor after registration. When addRegistered is
// returned, the caller owns the returned open dirFile (and any preRead entries
// collected for descriptor pricing) for single-descriptor enumeration.
func (w *worktreeWatcher) openAndAddAnchoredCredentialDir(rootHandle *os.Root, absPath, relSlash string, cost int, measured bool) (*os.File, []os.DirEntry, addOutcome) {
	dirFile, info, ok := openAnchoredDir(rootHandle, w.root, relSlash)
	if !ok {
		return nil, nil, addFailed
	}
	var preRead []os.DirEntry
	if measured {
		if !descriptors.WatchEntryDescriptors {
			cost = descriptors.DirectoryCost(0)
		} else {
			entries, readErr := dirFile.ReadDir(-1)
			if readErr != nil {
				_ = dirFile.Close()
				return nil, nil, addFailed
			}
			cost = descriptors.DirectoryCost(len(entries))
			if cost > descriptors.DirectoryCostCeiling() {
				_ = dirFile.Close()
				return nil, nil, addExhausted
			}
			preRead = entries
		}
	}
	outcome := w.addAnchoredDirFor(absPath, dirFile, info, cost, watchConsumerCredential)
	if outcome != addRegistered {
		_ = dirFile.Close()
		return nil, nil, outcome
	}
	// Recheck live path identity against the open descriptor after registration
	// so a persistent replacement during AddAnchored cannot leave coverage current.
	curInfo, curOK := lstatAnchoredDir(rootHandle, w.root, relSlash)
	if !curOK || !os.SameFile(info, curInfo) {
		w.bumpLossEpoch()
		_ = dirFile.Close()
		return nil, nil, addFailed
	}
	return dirFile, preRead, addRegistered
}

func (w *worktreeWatcher) addAnchoredDirFor(path string, dir *os.File, info os.FileInfo, cost int, consumer watchConsumers) addOutcome {
	anchored, ok := w.watcher.(anchoredPlatformWatcher)
	if !ok {
		w.bumpLossEpoch()
		return addFailed
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, exists := w.watched[path]; exists {
		prevInfo := w.cred.watchedInfo[path]
		if prevInfo != nil && info != nil && os.SameFile(prevInfo, info) {
			if w.watchOwners == nil {
				w.watchOwners = map[string]watchConsumers{}
			}
			w.watchOwners[path] = w.consumersOfLocked(path) | consumer
			return addRegistered
		}
		// Existing watch string is either unverified (installed via path Add by
		// another consumer) or proven to belong to a different object. Upgrade
		// or replace it via AddAnchored WITHOUT removing the existing watch
		// first, so a failed replacement never drops another consumer's coverage.
		existingOwners := w.consumersOfLocked(path)
		replaced, err := anchored.AddAnchored(path, dir)
		if err != nil {
			w.noteRegistrationFailureLocked(path, err)
			w.lossEpoch++
			return addFailed
		}
		if w.watchOwners == nil {
			w.watchOwners = map[string]watchConsumers{}
		}
		w.watchOwners[path] = existingOwners | consumer
		w.cred.setWatchedInfo(path, info)
		if replaced || (prevInfo != nil && (info == nil || !os.SameFile(prevInfo, info))) {
			w.lossEpoch++
			return addFailed
		}
		return addRegistered
	}
	if w.recursive {
		cost = 0
	} else if len(w.watched) >= w.maxDirs || !w.budget.Take(cost) {
		return addExhausted
	}
	if _, err := anchored.AddAnchored(path, dir); err != nil {
		w.budget.Give(cost)
		w.noteRegistrationFailureLocked(path, err)
		if errors.Is(err, errAnchoredWatchUnsupported) {
			w.lossEpoch++
		}
		return addFailed
	}
	w.watchLimit = false
	w.watched[path] = cost
	if w.watchOwners == nil {
		w.watchOwners = map[string]watchConsumers{}
	}
	w.watchOwners[path] = consumer
	w.cred.setWatchedInfo(path, info)
	w.spent += cost
	return addRegistered
}

// descendAnchoredParent walks every intermediate component of relSlash,
// checking Lstat(seg) for non-symlink directories (excluding .git and private
// paths) and verifying nextRoot.Stat(".") matches segInfo via os.SameFile after
// each OpenRoot(seg) step so concurrent in-root symlink swaps cannot redirect
// descent. It returns the leaf's parent *os.Root, leaf name, leaf Lstat info,
// and a close function for any intermediate roots opened during descent.
func descendAnchoredParent(rootHandle *os.Root, rootPath, relSlash string) (*os.Root, string, os.FileInfo, func(), bool) {
	relSlash = filepath.ToSlash(filepath.Clean(relSlash))
	if relSlash == "." || relSlash == "" || relSlash == ".." || strings.HasPrefix(relSlash, "../") {
		return nil, "", nil, nil, false
	}
	segments := strings.Split(relSlash, "/")
	curRoot := rootHandle
	var openedRoots []*os.Root
	closeRoots := func() {
		for _, r := range openedRoots {
			_ = r.Close()
		}
	}
	for idx, seg := range segments {
		prefix := strings.Join(segments[:idx+1], "/")
		if seg == ".git" || IsPrivatePath(filepath.Join(rootPath, filepath.FromSlash(prefix))) {
			closeRoots()
			return nil, "", nil, nil, false
		}
		segInfo, err := curRoot.Lstat(seg)
		if err != nil || segInfo.Mode()&os.ModeSymlink != 0 || !segInfo.IsDir() {
			closeRoots()
			return nil, "", nil, nil, false
		}
		if idx < len(segments)-1 {
			nextRoot, err := curRoot.OpenRoot(seg)
			if err != nil {
				closeRoots()
				return nil, "", nil, nil, false
			}
			openedRoots = append(openedRoots, nextRoot)
			dotInfo, statErr := nextRoot.Stat(".")
			if statErr != nil || !dotInfo.IsDir() || !os.SameFile(segInfo, dotInfo) {
				closeRoots()
				return nil, "", nil, nil, false
			}
			curRoot = nextRoot
			continue
		}
		return curRoot, seg, segInfo, closeRoots, true
	}
	closeRoots()
	return nil, "", nil, nil, false
}

// openAnchoredDir descends relSlash via descendAnchoredParent (verifying Lstat
// and nextRoot.Stat(".") os.SameFile on every intermediate segment) and opens
// the leaf directory once, verifying Lstat and Fstat refer to the same object.
func openAnchoredDir(rootHandle *os.Root, rootPath, relSlash string) (*os.File, os.FileInfo, bool) {
	parentRoot, leaf, leafInfo, closeRoots, ok := descendAnchoredParent(rootHandle, rootPath, relSlash)
	if !ok {
		return nil, nil, false
	}
	defer closeRoots()
	dirFile, err := parentRoot.Open(leaf)
	if err != nil {
		return nil, nil, false
	}
	fstat, err := dirFile.Stat()
	if err != nil || !fstat.IsDir() || !os.SameFile(leafInfo, fstat) {
		_ = dirFile.Close()
		return nil, nil, false
	}
	return dirFile, fstat, true
}

func lstatAnchoredDir(rootHandle *os.Root, rootPath, relSlash string) (os.FileInfo, bool) {
	_, _, leafInfo, closeRoots, ok := descendAnchoredParent(rootHandle, rootPath, relSlash)
	if !ok {
		return nil, false
	}
	closeRoots()
	return leafInfo, true
}

func (w *worktreeWatcher) consumersOfLocked(path string) watchConsumers {
	if owners, ok := w.watchOwners[path]; ok {
		return owners
	}
	if _, ok := w.watched[path]; ok {
		return watchConsumerCatalog
	}
	return 0
}

// applyCredentialRegistration serializes register/unregister ownership
// transitions per watcher using a monotonic generation fence so a stale
// unregister can never clear a newer registration or remove its watches.
func (w *worktreeWatcher) applyCredentialRegistration(gen uint64, registered bool) {
	w.cred.lifecycleMu.Lock()
	defer w.cred.lifecycleMu.Unlock()

	if !registered {
		w.mu.Lock()
		hook := w.cred.beforeReleaseHook
		w.mu.Unlock()
		if hook != nil {
			hook()
		}
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if gen < w.cred.appliedGen {
		return
	}
	w.cred.appliedGen = gen
	w.cred.registered = registered
	if registered {
		if _, ok := w.watched[w.root]; ok {
			if w.watchOwners == nil {
				w.watchOwners = map[string]watchConsumers{}
			}
			w.watchOwners[w.root] = w.consumersOfLocked(w.root) | watchConsumerCredential
		}
		return
	}
	w.cred.clearAll()
	w.releaseConsumerLocked(watchConsumerCredential)
}

func (w *worktreeWatcher) isCredentialRegistered() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cred.registered
}

func (w *worktreeWatcher) isWatchedBy(path string, consumer watchConsumers) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.watched[path]
	return ok && w.consumersOfLocked(path)&consumer != 0
}

func (w *worktreeWatcher) recordCredExhausted(path string, liveLoss bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.recordCredExhaustedLocked(path, liveLoss)
}

func (w *worktreeWatcher) recordCredExhaustedLocked(path string, liveLoss bool) {
	w.cred.seedFailed = true
	if w.cred.exhausted == nil {
		w.cred.exhausted = map[string]struct{}{}
	}
	if _, exists := w.cred.exhausted[path]; !exists {
		if len(w.cred.exhausted) < maxTrackedCredMissing {
			w.cred.exhausted[path] = struct{}{}
		} else {
			w.cred.exhaustedOverflow++
		}
		if liveLoss {
			w.lossEpoch++
		}
	}
}

func (w *worktreeWatcher) recordCredFailed(path string, liveLoss bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cred.seedFailed = true
	if w.watchLimit {
		w.recordCredExhaustedLocked(path, liveLoss)
		return
	}
	if w.cred.failed == nil {
		w.cred.failed = map[string]struct{}{}
	}
	if _, exists := w.cred.failed[path]; !exists {
		if len(w.cred.failed) < maxTrackedCredMissing {
			w.cred.failed[path] = struct{}{}
		} else {
			w.cred.failedOverflow++
		}
		if liveLoss {
			w.lossEpoch++
		}
	}
}

func (w *worktreeWatcher) clearCredMissing(path string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.cred.exhausted, path)
	delete(w.cred.failed, path)
}

func (w *worktreeWatcher) credentialCoverage() CredentialWatchCoverage {
	healthy := w.verifyRootHealth()
	w.mu.Lock()
	defer w.mu.Unlock()
	exhausted := len(w.cred.exhausted) + w.cred.exhaustedOverflow
	failed := len(w.cred.failed) + w.cred.failedOverflow
	_, rootWatched := w.watched[w.root]
	if !rootWatched {
		failed++
	}
	missing := exhausted + failed
	credWatched := 0
	for path := range w.watched {
		owners := w.consumersOfLocked(path)
		if owners&watchConsumerCredential != 0 || (w.recursive && owners != 0) {
			credWatched++
		}
	}
	live := healthy && rootWatched && !w.closed && !w.faulted && !w.overflowed && !w.startup.starting && w.cred.registered && w.opened.Value != 0
	complete := live && missing == 0 && !w.watchLimit
	stableIncomplete := live && !complete && failed == 0 && (exhausted > 0 || w.watchLimit)
	return CredentialWatchCoverage{
		Root:               w.root,
		Watching:           !w.closed,
		Registered:         w.cred.registered,
		Starting:           w.startup.starting,
		Ready:              w.startup.ready,
		Recursive:          w.recursive,
		Watched:            credWatched,
		Truncated:          missing,
		RegistrationFailed: failed > 0,
		Complete:           complete,
		Faulted:            w.faulted || !healthy,
		Overflowed:         w.overflowed,
		Overflows:          w.overflows,
		WatchLimit:         w.watchLimit,
		StableIncomplete:   stableIncomplete,
		LossEpoch:          w.lossEpoch,
		Incarnation:        w.incarnation,
		Opened:             w.opened,
	}
}

// releaseSubtreeFor clears one consumer's ownership on path and its
// descendants, removing a physical watch only when its last consumer leaves.
func (w *worktreeWatcher) releaseSubtreeFor(path string, consumer watchConsumers) {
	w.mu.Lock()
	defer w.mu.Unlock()
	prefix := path + string(os.PathSeparator)
	for watched, cost := range w.watched {
		if watched != path && !strings.HasPrefix(watched, prefix) {
			continue
		}
		owners := w.consumersOfLocked(watched) &^ consumer
		if owners != 0 {
			if w.watchOwners == nil {
				w.watchOwners = map[string]watchConsumers{}
			}
			w.watchOwners[watched] = owners
			continue
		}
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
}

// releaseConsumer clears one consumer's ownership across every watched path,
// releasing physical watches only when no other consumer still needs them.
func (w *worktreeWatcher) releaseConsumer(consumer watchConsumers) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.releaseConsumerLocked(consumer)
}

func (w *worktreeWatcher) releaseConsumerLocked(consumer watchConsumers) {
	for watched, cost := range w.watched {
		owners := w.consumersOfLocked(watched) &^ consumer
		if owners != 0 {
			if w.watchOwners == nil {
				w.watchOwners = map[string]watchConsumers{}
			}
			w.watchOwners[watched] = owners
			continue
		}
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
}

func (w *worktreeWatcher) handleCredentialBoundaryEvent(ctx context.Context, ev fsnotify.Event, relSlash string) {
	if !w.isCredentialRegistered() || w.cred.debounce == nil {
		return
	}
	if isGitMetadataPath(relSlash) || IsPrivatePath(ev.Name) {
		return
	}
	if w.scope != nil && w.scope.InControlPlane(relSlash) {
		return
	}
	info, statErr := os.Lstat(ev.Name)
	isDir := statErr == nil && info.IsDir()
	if ev.Op&fsnotify.Create != 0 && isDir && !w.recursive && !w.isWatchedBy(ev.Name, watchConsumerCredential) {
		changes := w.adoptCredentialTree(ev.Name, relSlash)
		w.cred.debounce.NotifyWorktreeChanges(ctx, w.root, changes, SourceWatcher)
		return
	}
	w.cred.debounce.NotifyWorktreeChanges(ctx, w.root, []WorktreeChange{{Path: relSlash, Kind: classifyWatcherChange(ev.Op, isDir, statErr)}}, SourceWatcher)
}

// adoptCredentialTree installs credential-consumer watches on a newly created
// or moved-in directory subtree through a root-confined handle, installing each
// directory watch before listing its entries and keeping .git directories,
// private paths, symlinks, and control-plane paths excluded.
func (w *worktreeWatcher) adoptCredentialTree(absDir, relDir string) []WorktreeChange {
	rootHandle, err := os.OpenRoot(w.root)
	if err != nil {
		w.bumpLossEpoch()
		return []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}
	}
	defer func() { _ = rootHandle.Close() }()

	type dirItem struct{ abs, rel string }
	queue := []dirItem{{abs: absDir, rel: relDir}}
	changes := []WorktreeChange{{Path: relDir, Kind: WorktreeChangeStructural}}
	inspected := 0
	needsResync := false

	for len(queue) > 0 && !needsResync {
		cur := queue[0]
		queue = queue[1:]

		if isGitMetadataPath(cur.rel) || IsPrivatePath(cur.abs) || (w.scope != nil && w.scope.InControlPlane(cur.rel)) {
			continue
		}
		dirFile, preRead, outcome := w.openAndAddAnchoredCredentialDir(rootHandle, cur.abs, cur.rel, 0, true)
		switch outcome {
		case addRegistered:
			w.clearCredMissing(cur.abs)
		case addExhausted:
			w.recordCredExhausted(cur.abs, true)
			needsResync = true
		default:
			w.recordCredFailed(cur.abs, true)
			needsResync = true
		}
		if needsResync {
			if dirFile != nil {
				_ = dirFile.Close()
			}
			break
		}

		visitEntries := func(entries []os.DirEntry) {
			for _, entry := range entries {
				inspected++
				if inspected > maxAdoptedChanges {
					w.bumpLossEpoch()
					needsResync = true
					break
				}
				name := entry.Name()
				if name == ".git" && entry.IsDir() {
					continue
				}
				childAbs := filepath.Join(cur.abs, name)
				if IsPrivatePath(childAbs) {
					continue
				}
				childRel := cur.rel + "/" + name
				if isGitMetadataPath(childRel) || (w.scope != nil && w.scope.InControlPlane(childRel)) {
					continue
				}
				changes = append(changes, WorktreeChange{Path: childRel, Kind: WorktreeChangeStructural})
				// DirEntry.IsDir is false for symlinks, keeping symlinked
				// subtrees outside the watched geometry.
				if entry.IsDir() {
					queue = append(queue, dirItem{abs: childAbs, rel: childRel})
				}
			}
		}
		if preRead != nil {
			visitEntries(preRead)
		} else {
			for !needsResync {
				entries, readErr := dirFile.ReadDir(adoptReadChunk)
				visitEntries(entries)
				if errors.Is(readErr, io.EOF) {
					break
				}
				if readErr != nil {
					w.bumpLossEpoch()
					needsResync = true
					break
				}
			}
		}
		_ = dirFile.Close()
	}

	if needsResync {
		return []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}
	}
	return changes
}

func (w *worktreeWatcher) bumpLossEpoch() {
	w.mu.Lock()
	w.lossEpoch++
	w.mu.Unlock()
}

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

// isGitMetadataPath reports whether rel names or lies inside a .git segment.
func isGitMetadataPath(rel string) bool {
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == ".git" || strings.HasPrefix(rel, ".git/") || strings.HasSuffix(rel, "/.git") || strings.Contains(rel, "/.git/") {
		return true
	}
	return false
}
