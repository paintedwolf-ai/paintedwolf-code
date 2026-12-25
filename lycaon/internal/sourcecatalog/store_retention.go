package sourcecatalog

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
)

// treeTouchInterval bounds how often an open stamps last use on the file.
const treeTouchInterval = 24 * time.Hour

// Structural scratch is unlinked as it is created, so one still visible this
// long after its last write was left behind by an interrupted engine.
const structuralScratchGrace = time.Minute

// ReconcileTreeStores expires unused generations, removes declarations of roots
// that attached does not hold, and reclaims inactive storage toward the
// retention target.
func (c *TreeStores) ReconcileTreeStores(ctx context.Context, attached []string) (int, error) {
	return c.reconcileTreeStores(ctx, attached, defaultTreeStorePolicy())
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

func (c *TreeStores) reconcileTreeStores(ctx context.Context, attached []string, policy treeStorePolicy) (int, error) {
	if c == nil || policy.retention <= 0 {
		return 0, nil
	}
	entries, err := c.storedFiles(attached)
	if err != nil || len(entries) == 0 {
		return 0, err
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
	for _, file := range c.declManager().Files() {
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
			info, err := entry.Info()
			if err != nil || time.Since(info.ModTime()) < structuralScratchGrace {
				continue
			}
			holds.filesystemCall()
			if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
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
			total += treeStoreBytes(file)
			continue
		}
		if entry.unattached || lastTreeUse(file).Before(cutoff) {
			if err := removeTreeStore(file); err != nil {
				errs = append(errs, err)
				continue
			}
			removed++
			continue
		}
		if err := checkpointTreeStore(ctx, file, policy.vacuumPages); err != nil {
			errs = append(errs, err)
		}
		size := treeStoreBytes(file)
		total += size
		kept = append(kept, generation{file: file, lastUsed: lastTreeUse(file), bytes: size})
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].lastUsed.Before(kept[j].lastUsed) })
	for _, g := range kept {
		if total <= policy.maxBytes {
			break
		}
		if err := removeTreeStore(g.file); err != nil {
			errs = append(errs, err)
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

// treeStoreBytes is the size of a generation with its sidecars.
func treeStoreBytes(file string) int64 {
	holds.filesystemCall()
	var total int64
	for _, candidate := range enginepaths.SQLiteFiles(file) {
		if info, err := os.Stat(candidate); err == nil {
			total += info.Size()
		}
	}
	return total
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
	for _, store := range c.trees {
		store.core().mu.Lock()
		store.core().retired = true
		store.core().mu.Unlock()
	}
	c.mu.Unlock()
	if err := c.Drain(ctx); err != nil {
		// Retirement is irreversible. Finish joining canceled writers before
		// admitting a replacement store, while preserving the caller's error.
		_ = c.Drain(cleanupCtx)
		releaseWriters := c.lockTreeWriters(cleanupCtx)
		c.mu.Lock()
		c.trees = nil
		c.mu.Unlock()
		releaseWriters()
		return err
	}
	releaseWriters := c.lockTreeWriters(cleanupCtx)
	defer releaseWriters()
	c.mu.Lock()
	c.trees = nil
	c.mu.Unlock()
	c.clearDeclarationStores(ctx)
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
	retirement := c.beginRootRetirement("", rootPath)
	c.treeLifecycle.Unlock()
	defer c.closeGate(gate)
	return errors.Join(c.releaseDeclarationRoot(ctx, rootPath), retirement.finish(ctx))
}

// beginRootRetirement runs with the tree lifecycle locked. Physical checkpoint
// files are shared by projects and are removed only by last-root retirement.
func (c *TreeStores) beginRootRetirement(projectID, rootPath string) rootRetirement {

	var pending []<-chan struct{}
	var files []string
	var retiredStores []projectionStore
	var closes deferredCloses
	c.mu.Lock()
	for key, store := range c.trees {
		core := store.core()
		if filepath.Clean(core.root.Path) != rootPath || (projectID != "" && core.projectID != projectID) {
			continue
		}
		core.mu.Lock()
		core.retired = true
		if index, ok := store.(*indexStore); ok {
			if index.inventory.cancel != nil {
				index.inventory.cancel()
				pending = append(pending, index.inventory.done)
			}
			pending = append(pending, index.observations.CancelAll()...)
			if done := index.checkpoint.Drain(); done != nil {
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
			if projectID == "" {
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
		if projectID == "" {
			files = append(files, core.file)
		}
		retiredStores = append(retiredStores, store)
		core.mu.Unlock()
		if projectID == "" {
			delete(c.trees, key)
		}
	}
	c.mu.Unlock()
	return rootRetirement{pending: pending, files: files, stores: retiredStores, closes: closes}
}

type rootRetirement struct {
	pending []<-chan struct{}
	files   []string
	stores  []projectionStore
	// closes release structures taken under the tree locks.
	closes deferredCloses
}

func (r rootRetirement) finish(ctx context.Context) error {
	r.closes.run()
	var cancelErr error
	for _, done := range r.pending {
		if cancelErr == nil {
			select {
			case <-ctx.Done():
				cancelErr = ctx.Err()
			case <-done:
				continue
			}
		}
		<-done
	}
	// Retirement cannot be rolled back. Preserve context values while joining
	// writers even when the initiating request has been canceled.
	releaseWriters := lockProjectionWriters(context.WithoutCancel(ctx), r.stores)
	defer releaseWriters()
	if cancelErr != nil {
		return cancelErr
	}
	var errs []error
	for _, file := range r.files {
		if err := removeTreeStore(file); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *TreeStores) lockTreeWriters(ctx context.Context) func() {
	c.mu.Lock()
	stores := make([]projectionStore, 0, len(c.trees))
	for _, store := range c.trees {
		stores = append(stores, store)
	}
	c.mu.Unlock()
	return lockProjectionWriters(ctx, stores)
}

func lockProjectionWriters(ctx context.Context, stores []projectionStore) func() {
	var releases []func()
	for _, store := range stores {
		index, ok := store.(*indexStore)
		if !ok {
			continue
		}
		release, err := index.writer.Lock(ctx)
		if err == nil {
			releases = append(releases, release)
		}
	}
	return func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
}

// lastTreeUse is the newest modification among a generation's files.
func lastTreeUse(file string) time.Time {
	holds.filesystemCall()
	var newest time.Time
	for _, candidate := range enginepaths.SQLiteFiles(file) {
		if info, err := os.Stat(candidate); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	return newest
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
	if now.Sub(s.touched) < treeTouchInterval {
		return func() {}
	}
	s.touched = now
	file := s.file
	return func() {
		holds.filesystemCall()
		_ = os.Chtimes(file, now, now)
	}
}

// SuspendProjectStores retires in-memory projection stores for a parked project
// while keeping the persisted SQLite generation files intact on disk.
func (c *TreeStores) SuspendProjectStores(projectID string) {
	if c == nil {
		return
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return
	}
	var closes deferredCloses
	defer func() { closes.run() }()
	c.suspendProjectDeclarations(projectID)
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, s := range c.trees {
		core := s.core()
		if core.projectID != projectID {
			continue
		}
		core.mu.Lock()
		retired, release := retireTreeStoreLocked(s)
		core.mu.Unlock()
		closes = append(closes, release)
		if retired {
			delete(c.trees, key)
		}
	}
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
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
		}
	}
	if err := c.drainDeclarations(ctx); err != nil {
		return err
	}
	return nil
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
	// watch opens a root's change watch; nil leaves roots unwatched.
	watch           func(context.Context, string) error
	Directories     *Directories
	scopesMu        sync.RWMutex
	scopes          ScopeProvider
	sharedStructure sharedStructureCoordinator
	diagMu          sync.Mutex
	diagSampler     *DiagnosticSampler
	diagActive      bool
	coverage        atomic.Pointer[func(CoverageChange)]
	declOnce        sync.Once
	decl            *declindex.Manager
}
