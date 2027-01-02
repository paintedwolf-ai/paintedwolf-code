package sourcecatalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/workcount"
)

// Structural scratch is unlinked as it is created, so one still visible this
// long after its last write was left behind by an interrupted engine.
const structuralScratchGrace = time.Minute

// ReconcileTreeStores expires unused generations, removes declarations of roots
// that attached does not hold, and reclaims inactive storage toward the
// retention target.
func (c *TreeStores) ReconcileTreeStores(ctx context.Context, attached []string) (int, error) {
	return c.reconcileTreeStores(ctx, attached, defaultTreeStorePolicy())
}

func (c *TreeStores) admitDeclarationStore(ctx context.Context, rootPath, file string, admit func() error) error {
	for {
		workcount.RLockCounted(ctx, &c.treeLifecycle)
		gate := c.gates.covering(rootPath, file)
		if gate == nil {
			err := admit()
			c.treeLifecycle.RUnlock()
			return err
		}
		c.treeLifecycle.RUnlock()
		if err := waitGate(ctx, gate); err != nil {
			return err
		}
	}
}

// storedFile is one entry of the folders that hold rebuildable storage.
type storedFile struct {
	os.DirEntry
	path string
	// database is path without a sidecar's suffix.
	database   string
	unattached bool
}

// storedFiles lists generations and declarations. Only a declaration file's
// name says which attached root it belongs to.
func (c *TreeStores) storedFiles(attached []string) ([]storedFile, error) {
	treeDir, err := c.treeDirPath()
	if err != nil {
		return nil, err
	}
	declarationDir, err := c.declarationDirPath()
	if err != nil {
		return nil, err
	}
	held := make(map[string]bool, len(attached))
	for _, root := range attached {
		held[declindex.AttachmentOf(cleanAbs(root))] = true
	}
	var files []storedFile
	for _, dir := range []string{treeDir, declarationDir} {
		holds.filesystemCall()
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			file := storedFile{DirEntry: entry, path: filepath.Join(dir, entry.Name())}
			file.database = file.path
			for _, suffix := range enginepaths.SQLiteSidecarSuffixes() {
				file.database = strings.TrimSuffix(file.database, suffix)
			}
			file.unattached = dir == declarationDir && !held[declindex.FileAttachment(entry.Name())]
			files = append(files, file)
		}
	}
	return files, nil
}

// removeRetiredDeclarationDirs removes declaration store folders from earlier
// format versions (for example declarations-v1) beside the current store dir.
func (c *TreeStores) removeRetiredDeclarationDirs() error {
	declarationDir, err := c.declarationDirPath()
	if err != nil {
		return err
	}
	parent, current := filepath.Dir(declarationDir), filepath.Base(declarationDir)
	holds.filesystemCall()
	entries, err := os.ReadDir(parent)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || name == current || !strings.HasPrefix(name, "declarations-v") {
			continue
		}
		holds.filesystemCall()
		if removeErr := os.RemoveAll(filepath.Join(parent, name)); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			errs = append(errs, removeErr)
		}
	}
	return errors.Join(errs...)
}

func (c *TreeStores) reconcileTreeStores(ctx context.Context, attached []string, policy treeStorePolicy) (int, error) {
	if c == nil || policy.retention <= 0 {
		return 0, nil
	}
	retiredErr := c.removeRetiredDeclarationDirs()
	entries, err := c.storedFiles(attached)
	if err != nil || len(entries) == 0 {
		return 0, errors.Join(retiredErr, err)
	}
	// Generations no store has open are claimed before their files are
	// checkpointed or removed; a store opening one waits for this pass.
	gate := &treeGate{}
	if err := c.lockGate(ctx, gate); err != nil {
		return 0, err
	}
	c.mu.Lock()
	open := make(map[string]struct{}, len(c.trees))
	for _, s := range c.trees {
		open[s.core().file] = struct{}{}
		if index, ok := s.(*indexStore); ok {
			open[index.structureFile] = struct{}{}
		}
	}
	c.mu.Unlock()
	for file := range c.declManager().OpenFiles() {
		open[file] = struct{}{}
	}
	gate.files = map[string]bool{}
	present := make(map[string]bool, len(entries))
	for _, entry := range entries {
		present[entry.path] = true
		if _, live := open[entry.database]; !live {
			gate.files[entry.database] = true
		}
	}
	c.treeLifecycle.Unlock()
	defer c.closeGate(gate)
	cutoff := time.Now().Add(-policy.retention)
	removed := 0
	var errs []error
	if retiredErr != nil {
		errs = append(errs, retiredErr)
	}
	type generation struct {
		file     string
		lastUsed time.Time
		bytes    int64
	}
	var kept []generation
	var total int64
	scratch := 0
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		name, file := entry.Name(), entry.path
		if strings.HasPrefix(name, "structural-") && strings.HasSuffix(name, ".tmp") {
			info, infoErr := entry.Info()
			if infoErr != nil || time.Since(info.ModTime()) < structuralScratchGrace {
				continue
			}
			holds.filesystemCall()
			if removeErr := os.Remove(file); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				errs = append(errs, removeErr)
				continue
			}
			scratch++
			continue
		}
		if file != entry.database {
			// A sidecar alone is what a failed removal left.
			if _, live := open[entry.database]; !live && !present[entry.database] {
				errs = append(errs, removeTreeStore(entry.database))
			}
			continue
		}
		if !strings.HasSuffix(name, treeFileSuffix) && !strings.HasSuffix(name, structuralFileSuffix) {
			continue
		}
		if _, live := open[file]; live {
			_, size, statErr := statTreeStore(file)
			if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
				errs = append(errs, statErr)
			}
			total += size
			continue
		}
		lastUsed, _, statErr := statTreeStore(file)
		if statErr != nil {
			if !errors.Is(statErr, os.ErrNotExist) {
				errs = append(errs, statErr)
			}
			continue
		}
		if entry.unattached || lastUsed.Before(cutoff) {
			if removeErr := removeTreeStore(file); removeErr != nil {
				errs = append(errs, removeErr)
				continue
			}
			removed++
			continue
		}
		if cpErr := checkpointTreeStore(ctx, file, policy.vacuumPages); cpErr != nil {
			errs = append(errs, cpErr)
		}
		lastUsed, size, statErr := statTreeStore(file)
		if statErr != nil {
			if !errors.Is(statErr, os.ErrNotExist) {
				errs = append(errs, statErr)
			}
			continue
		}
		total += size
		kept = append(kept, generation{file: file, lastUsed: lastUsed, bytes: size})
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].lastUsed.Before(kept[j].lastUsed) })
	for _, g := range kept {
		if total <= policy.maxBytes {
			break
		}
		if removeErr := removeTreeStore(g.file); removeErr != nil {
			errs = append(errs, removeErr)
			continue
		}
		total -= g.bytes
		removed++
	}
	if scratch > 0 {
		slog.DebugContext(ctx, "Removed orphaned structural scratch", "files", scratch)
	}
	return removed, errors.Join(errs...)
}

// statTreeStore returns the newest modification time and total byte size of a
// generation and its sidecars. Missing sidecars are ignored; if the main file
// is absent, os.ErrNotExist is returned.
func statTreeStore(file string) (time.Time, int64, error) {
	holds.filesystemCall()
	var newest time.Time
	var total int64
	var errs []error
	for i, candidate := range enginepaths.SQLiteFiles(file) {
		info, err := os.Stat(candidate)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if i == 0 {
					return time.Time{}, 0, err
				}
				continue
			}
			errs = append(errs, err)
			continue
		}
		total += info.Size()
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	if len(errs) > 0 {
		return time.Time{}, 0, errors.Join(errs...)
	}
	return newest, total, nil
}

// ClearTreeStores drains all cache writers and runs clearStorage while new
// stores are excluded. Existing generation pins keep their immutable storage
// until the last reader releases them.
func (c *TreeStores) ClearTreeStores(ctx context.Context, clearStorage func() error) error {
	if c == nil {
		return nil
	}
	gate := &treeGate{}
	if err := c.lockGate(ctx, gate); err != nil {
		return err
	}
	c.treeLifecycle.Unlock()
	defer c.closeGate(gate)
	cleanupCtx := context.WithoutCancel(ctx)
	c.mu.Lock()
	retired := make([]projectionStore, 0, len(c.trees))
	for _, store := range c.trees {
		store.core().mu.Lock()
		store.core().retired = true
		store.core().retireGate = gate
		store.core().mu.Unlock()
		retired = append(retired, store)
	}
	c.mu.Unlock()
	if err := c.Drain(ctx); err != nil {
		// Retirement is irreversible. Finish joining canceled writers before
		// admitting a replacement store, while preserving the caller's error.
		_ = c.Drain(cleanupCtx)
		joinRetiredWriters(cleanupCtx, retired)
		c.mu.Lock()
		c.trees = nil
		c.mu.Unlock()
		return err
	}
	joinRetiredWriters(cleanupCtx, retired)
	c.mu.Lock()
	c.trees = nil
	c.mu.Unlock()
	c.declManager().Clear(ctx)
	if clearStorage == nil {
		return nil
	}
	holds.filesystemCall()
	return clearStorage()
}

// ReleaseTreeRoot retires rebuildable stores after the last project detaches a
// filesystem root. Readers that already pinned a generation keep their open
// handles; no new writer can enter the retired stores.
func (c *TreeStores) ReleaseTreeRoot(ctx context.Context, rootPath string) error {
	if c == nil {
		return nil
	}
	rootPath = filepath.Clean(strings.TrimSpace(rootPath))
	if rootPath == "" || rootPath == "." {
		return nil
	}
	gate := &treeGate{root: rootPath}
	if err := c.lockGate(ctx, gate); err != nil {
		return err
	}
	retirement := c.beginRootRetirement("", rootPath, true, false, false)
	c.treeLifecycle.Unlock()
	defer c.closeGate(gate)
	defer c.places.forget(rootPath)
	// Include nested stores held by this attachment, after the last tree walk
	// that could have started another warm.
	retirement.retireDecls = func() error { return c.declManager().ReleaseRoot(ctx, rootPath) }
	return retirement.finish(ctx)
}

type retiredTreeEntry struct {
	key   string
	store projectionStore
}

// beginRootRetirement runs with the tree lifecycle locked and marks every store
// kept per project and folder (trees and declarations) as retired without
// forgetting it yet. Registered stores remain visible as open until finish
// completes draining writers, readers, and warm-ups; when keepRegistered is
// true (under a fence), forgetting is deferred until the fence ends.
func (c *TreeStores) beginRootRetirement(projectID, rootPath string, deleteFiles, keepRegistered, skipFenced bool) rootRetirement {
	var pending []<-chan struct{}
	var files []string
	var retiredStores []projectionStore
	var entries []retiredTreeEntry
	var closes deferredCloses
	var retireGate *treeGate
	if !keepRegistered {
		retireGate = &treeGate{done: make(chan struct{})}
	}
	c.mu.Lock()
	for key, store := range c.trees {
		core := store.core()
		if (rootPath != "" && filepath.Clean(core.root.Path) != rootPath) ||
			(projectID != "" && core.projectID != projectID) ||
			(skipFenced && c.isRootFenced(core.projectID, core.root.Path)) {
			continue
		}
		core.mu.Lock()
		core.retired = true
		if retireGate != nil && core.retireGate == nil {
			core.retireGate = retireGate
		}
		if index, ok := store.(*indexStore); ok {
			if index.inventory.cancel != nil {
				index.inventory.cancel()
				pending = append(pending, index.inventory.done)
			}
			pending = append(pending, index.observations.CancelAll()...)
			if done := index.checkpoint.Drain(); done != nil {
				pending = append(pending, done)
			}
			if done := index.compaction.Drain(); done != nil {
				pending = append(pending, done)
			}
			if index.diagCancel != nil {
				index.diagCancel()
				pending = append(pending, index.diagDone)
			}
			index.pins.drained = true
			closes = append(closes, index.detachStructuresLocked(true))
			if idle := index.navigation.Drain(); idle != nil {
				pending = append(pending, idle)
			}
			if deleteFiles {
				files = append(files, index.structureFile)
			}
		}
		if core.building {
			core.cancel()
			pending = append(pending, core.done)
		}
		for _, build := range store.contentBuilds() {
			build.cancel()
			pending = append(pending, build.done)
		}
		if deleteFiles {
			files = append(files, core.file)
		}
		retiredStores = append(retiredStores, store)
		entries = append(entries, retiredTreeEntry{key: key, store: store})
		core.mu.Unlock()
	}
	c.mu.Unlock()
	var forgetTrees func()
	if !keepRegistered && len(entries) > 0 {
		forgetTrees = func() {
			c.mu.Lock()
			for _, entry := range entries {
				if c.trees[entry.key] == entry.store {
					delete(c.trees, entry.key)
				}
			}
			c.mu.Unlock()
			close(retireGate.done)
		}
	}
	return rootRetirement{
		pending:     pending,
		files:       files,
		stores:      retiredStores,
		closes:      closes,
		forgetTrees: forgetTrees,
		retireDecls: func() error {
			return c.declManager().RetireBinding(projectID, rootPath, deleteFiles, keepRegistered, skipFenced)
		},
	}
}

type rootRetirement struct {
	pending []<-chan struct{}
	files   []string
	stores  []projectionStore
	// closes release structures taken under the tree locks.
	closes deferredCloses
	// forgetTrees removes drained retired tree entries after writers end.
	forgetTrees func()
	// retireDecls runs after tree walks are joined and tree write locks are
	// released so warmAttached cannot start a new declaration warm after
	// declaration retirement.
	retireDecls func() error
}

func (r rootRetirement) finish(ctx context.Context) error {
	r.closes.run()
	var cancelErr error
	for _, done := range r.pending {
		if cancelErr == nil {
			cancelErr = joinWork(ctx, done)
		}
		<-done
	}
	// Retirement cannot be rolled back. Preserve context values while joining
	// writers even when the initiating request has been canceled.
	joinRetiredWriters(context.WithoutCancel(ctx), r.stores)
	var errs []error
	if cancelErr != nil {
		errs = append(errs, cancelErr)
	} else {
		for _, file := range r.files {
			if err := removeTreeStore(file); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if r.forgetTrees != nil {
		r.forgetTrees()
	}
	if r.retireDecls != nil {
		if declErr := r.retireDecls(); declErr != nil {
			errs = append(errs, declErr)
		}
	}
	return errors.Join(errs...)
}

// joinRetiredWriters waits for any active writer on each retired store in turn
// and releases it before moving to the next store, because retired stores admit
// no new write.
func joinRetiredWriters(ctx context.Context, stores []projectionStore) {
	for _, store := range stores {
		index, ok := store.(*indexStore)
		if !ok {
			continue
		}
		release, err := index.writer.Lock(ctx)
		if err == nil {
			release()
		}
	}
}

func removeTreeStore(file string) error {
	holds.filesystemCall()
	var errs []error
	for _, candidate := range enginepaths.SQLiteFiles(file) {
		if err := os.Remove(candidate); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Rate-limited timestamps keep actively read generations eligible for
// retention. The returned stamp runs after the store is unlocked.
func (s *storeCore) touchLocked(now time.Time) func() {
	if now.Sub(s.touched) < declindex.DefaultTouchInterval {
		return func() {}
	}
	s.touched = now
	file := s.file
	return func() {
		holds.filesystemCall()
		_ = os.Chtimes(file, now, now)
	}
}

// SuspendProjectStores retires in-memory projection and declaration stores for
// a parked project while keeping the persisted SQLite files intact on disk.
func (c *TreeStores) SuspendProjectStores(ctx context.Context, projectID string) {
	if c == nil {
		return
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return
	}
	c.treeLifecycle.Lock()
	retirement := c.beginRootRetirement(projectID, "", false, false, true)
	c.treeLifecycle.Unlock()
	_ = retirement.finish(context.WithoutCancel(ctx))
}

func (c *TreeStores) releaseStore(_ string, store projectionStore) {
	c.finishStoreUse(store, true)
}

// reapStore rechecks the store limit after background work or an overlay that
// kept a store open has ended.
func (c *TreeStores) reapStore(_ string, store projectionStore) {
	c.finishStoreUse(store, false)
}

func (c *TreeStores) finishStoreUse(store projectionStore, dropHolder bool) {
	if c == nil || store == nil {
		return
	}
	var closes deferredCloses
	c.mu.Lock()
	if dropHolder {
		core := store.core()
		core.mu.Lock()
		if core.holders > 0 {
			core.holders--
		}
		core.mu.Unlock()
	}
	if len(c.trees) > max(1, c.limit) {
		closes = append(closes, c.evictTreeStores(c.mostRecentlyUsedKeyLocked()))
	}
	c.mu.Unlock()
	closes.run()
}

func (c *TreeStores) mostRecentlyUsedKeyLocked() string {
	var newestKey string
	var newest time.Time
	for key, s := range c.trees {
		used := s.core().lastUsed
		if newestKey == "" || used.After(newest) {
			newestKey, newest = key, used
		}
	}
	return newestKey
}

// evictTreeStores runs under the map lock; the returned close releases the
// evicted stores' structures once the caller unlocks.
func (c *TreeStores) evictTreeStores(keep string) func() {
	var closes deferredCloses
	limit := max(1, c.limit)
	if len(c.trees) <= limit {
		return closes.run
	}
	candidates := make([]string, 0, len(c.trees)-1)
	for key := range c.trees {
		if key != keep {
			candidates = append(candidates, key)
		}
	}
	// Last use is protected by the tree-store map lock.
	sort.Slice(candidates, func(i, j int) bool {
		return c.trees[candidates[i]].core().lastUsed.Before(c.trees[candidates[j]].core().lastUsed)
	})
	for _, key := range candidates {
		store := c.trees[key]
		core := store.core()
		// Loading a store may perform disk I/O under its lock. Eviction must
		// never hold up unrelated roots while that store is busy.
		if !core.mu.TryLock() {
			continue
		}
		retired, release := retireTreeStoreLocked(store)
		core.mu.Unlock()
		closes = append(closes, release)
		if retired {
			delete(c.trees, key)
			if len(c.trees) <= limit {
				return closes.run
			}
		}
	}
	return closes.run
}

// Drain cancels in-flight catalog builds and waits for them and the tree
// stores to settle, or for ctx to end.
func (c *Catalog) Drain(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.Literals.cache.seal()
	c.mu.Lock()
	var pending []<-chan struct{}
	for _, rec := range c.records {
		if rec.build != nil {
			rec.build.cancel()
			pending = append(pending, rec.build.done)
		}
	}

	c.mu.Unlock()
	for _, done := range pending {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
		}
	}
	if err := c.Trees.Drain(ctx); err != nil {
		return err
	}
	return c.Literals.cache.join(ctx)
}

func (c *TreeStores) Drain(ctx context.Context) error {
	if c == nil {
		return nil
	}
	var closes deferredCloses
	c.mu.Lock()
	var pending []<-chan struct{}
	for _, s := range c.trees {
		core := s.core()
		core.mu.Lock()
		if index, ok := s.(*indexStore); ok {
			if index.inventory.cancel != nil {
				index.inventory.cancel()
				pending = append(pending, index.inventory.done)
			}
			pending = append(pending, index.observations.CancelAll()...)
			if done := index.checkpoint.Drain(); done != nil {
				pending = append(pending, done)
			}
			if done := index.compaction.Drain(); done != nil {
				pending = append(pending, done)
			}
			if index.diagCancel != nil {
				index.diagCancel()
				pending = append(pending, index.diagDone)
			}
			index.pins.drained = true
			closes = append(closes, index.detachStructuresLocked(true))
			if idle := index.navigation.Drain(); idle != nil {
				pending = append(pending, idle)
			}
		}
		if core.building {
			core.cancel()
			pending = append(pending, core.done)
		}
		for _, build := range s.contentBuilds() {
			build.cancel()
			pending = append(pending, build.done)
		}
		core.mu.Unlock()
	}
	c.mu.Unlock()
	closes.run()
	for _, done := range pending {
		if err := joinWork(ctx, done); err != nil {
			return err
		}
	}
	return c.declManager().Drain(ctx)
}

// joinWork waits for one writer. It consults ctx only while the writer is
// unfinished, so finished work never reports a caller that left.
func joinWork(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		return nil
	}
}

// TreeStores owns rebuildable disk generations and their writer lifetimes.
type TreeStores struct {
	mu            treeMutex
	trees         map[string]projectionStore
	limit         int
	treeDir       string
	treeLifecycle treeRWMutex
	fencedMu      sync.Mutex
	fenced        map[rootBinding]int
	// gates hold new stores back while lifecycle work does its file I/O
	// outside the tree locks. Guarded by treeLifecycle.
	gates  treeGates
	broker *backgroundwork.Broker
	// volumes reads the mounts below a root; nil reads the system's.
	volumes func(string) fspath.Volumes
	// now is the clock that ages whole-tree reads; nil reads the system's.
	now func() time.Time
	// watch opens a root's change watch; nil leaves roots unwatched.
	watch           func(context.Context, string) error
	Directories     *Directories
	scopesMu        sync.RWMutex
	scopes          ScopeProvider
	sharedStructure sharedStructureCoordinator
	diagnostic      diagnosticSlot
	places          rootPlaces
	coverage        atomic.Pointer[func(CoverageChange)]
	secretMatcher   atomic.Pointer[secretmatch.Matcher]
	declOnce        sync.Once
	decl            *declindex.Manager
}

func (c *TreeStores) clock() time.Time {
	if c == nil || c.now == nil {
		return time.Now()
	}
	return c.now()
}

func (c *TreeStores) volumesBelow(dir string) fspath.Volumes {
	if c.volumes != nil {
		return c.volumes(dir)
	}
	return fspath.VolumesBelow(dir)
}

// Maintenance changes storage bytes without renewing reader activity.
func checkpointTreeStore(ctx context.Context, file string, vacuumPages int) (err error) {
	if strings.HasSuffix(file, structuralFileSuffix) {
		return nil
	}
	lastUsed, _, err := statTreeStore(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { err = errors.Join(err, restoreTreeUse(file, lastUsed)) }()
	database, err := openTreeDB(ctx, file)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, database.Close()) }()
	if _, err := database.ExecContext(ctx, fmt.Sprintf("PRAGMA incremental_vacuum(%d)", vacuumPages)); err != nil {
		return err
	}
	_, err = database.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	return err
}

func restoreTreeUse(file string, lastUsed time.Time) error {
	var errs []error
	for _, candidate := range enginepaths.SQLiteFiles(file) {
		if err := os.Chtimes(candidate, lastUsed, lastUsed); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type treeStorePolicy struct {
	retention   time.Duration
	maxBytes    int64
	vacuumPages int
}

var treePolicyOnce sync.Once
var treePolicy treeStorePolicy

func defaultTreeStorePolicy() treeStorePolicy {
	treePolicyOnce.Do(func() {
		raw, err := config.Read(config.StorageSourceCatalog)
		if err != nil {
			panic(fmt.Errorf("source catalog retention: %w", err))
		}
		treePolicy, err = decodeTreeStorePolicy(raw)
		if err != nil {
			panic(err)
		}
	})
	return treePolicy
}

func decodeTreeStorePolicy(raw []byte) (treeStorePolicy, error) {
	var file struct {
		Catalog struct {
			Days   int   `yaml:"retention_days"`
			Bytes  int64 `yaml:"max_total_bytes"`
			Vacuum int   `yaml:"vacuum_pages"`
		} `yaml:"source_catalog"`
	}
	if err := config.DecodeYAML(raw, &file); err != nil {
		return treeStorePolicy{}, fmt.Errorf("source catalog retention: %w", err)
	}
	if file.Catalog.Days <= 0 || file.Catalog.Bytes <= 0 || file.Catalog.Vacuum <= 0 {
		return treeStorePolicy{}, fmt.Errorf("source catalog retention requires positive age, byte and vacuum budgets")
	}
	return treeStorePolicy{retention: time.Duration(file.Catalog.Days) * 24 * time.Hour, maxBytes: file.Catalog.Bytes, vacuumPages: file.Catalog.Vacuum}, nil
}
