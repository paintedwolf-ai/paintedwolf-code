package sourcecatalog

import (
	"context"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/repochange"
)

// InvalidateRoot marks generations containing rootPath stale.
func (c *Catalog) InvalidateRoot(rootPath string, paths ...string) {
	c.InvalidateRootChange(rootPath, paths, repochange.StructuralPathSet{Paths: paths, Full: len(paths) == 0})
}

func (c *Catalog) InvalidateRootChange(rootPath string, contentPaths []string, structural repochange.StructuralPathSet) {
	rootPhys := c.invalidateRootContent(c.resolveEventRoot(rootPath), contentPaths)
	if rootPhys == "" {
		return
	}
	c.invalidateRootStructure(rootPhys, structural)
	c.adoptEpoch(rootPhys)
}

func (c *Catalog) resolveEventRoot(rootPath string) string {
	if c != nil {
		if phys, ok := c.Trees.resolvePhysicalDir(rootPath); ok {
			if old := c.Trees.places.known(rootPath); old != "" && old != phys {
				c.Trees.notePhysicalPlace(rootPath, phys)
			}
			return string(phys)
		}
	}
	return cleanAbs(rootPath)
}

func (c *Catalog) onRecordRootMoved(rootPath string) {
	if c == nil || rootPath == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, rec := range c.records {
		for _, root := range rec.roots {
			if cleanAbs(root.Path) != rootPath && cleanAbs(root.watchRoot()) != rootPath {
				continue
			}
			rec.stale = true
			rec.fullReconcile = true
			rec.dirtyPaths = nil
			rec.mustAdvanceRevision = true
			rec.observed = repochange.Epoch{}
			rec.snapshot.Epochs = nil
			break
		}
	}
}

func (c *Catalog) invalidateRootResolved(rootPhys string, paths ...string) {
	c.invalidateRootChangeResolved(rootPhys, paths, repochange.StructuralPathSet{Paths: paths, Full: len(paths) == 0})
}

func (c *Catalog) invalidateRootChangeResolved(rootPhys string, contentPaths []string, structural repochange.StructuralPathSet) {
	rootPhys = c.invalidateRootContent(rootPhys, contentPaths)
	if rootPhys == "" {
		return
	}
	c.invalidateRootStructure(rootPhys, structural)
	c.adoptEpoch(rootPhys)
}

// adoptEpoch takes over rootPhys's current epoch for each generation with
// nothing pending. While a change that may touch it is on its way, a
// generation keeps its epoch; the end of the delivery calls again.
func (c *Catalog) adoptEpoch(rootPhys string) {
	rootPhys = cleanAbs(rootPhys)
	if c == nil || rootPhys == "" {
		return
	}
	c.observeRecords(rootPhys)
	c.Trees.adoptTreeEpoch(rootPhys)
}

// observeRecords marks rootPhys's current epoch classified. A generation with
// nothing pending adopts it, so a change that left the tree alone costs no walk.
func (c *Catalog) observeRecords(rootPhys string) {
	epoch := repochange.CurrentEpochByKey(repochange.PhysicalKey(rootPhys))
	if repochange.DeliveringByKey(repochange.PhysicalKey(rootPhys), repochange.PhysicalKey(rootPhys)) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, rec := range c.records {
		for _, root := range rec.roots {
			if c.Trees.places.key(root.Path) != rootPhys {
				continue
			}
			rec.observed = epoch
			if _, pinned := rec.snapshot.Epochs[root.ID]; pinned && rec.build == nil && !rec.stale {
				rec.snapshot = rec.snapshot.pinnedAt(root.ID, epoch)
			}
			break
		}
	}
}

func (c *Catalog) invalidateRootContent(rootPath string, paths []string) string {
	rootPath = c.markRootStale(rootPath, true, paths...)
	if rootPath != "" {
		c.Literals.cache.invalidate(rootPath, paths)
		c.Trees.invalidateContent(rootPath)
	}
	return rootPath
}

func (c *Catalog) invalidateRootStructure(rootPath string, structural repochange.StructuralPathSet) {
	if structural.Full {
		c.Trees.invalidateTrees(rootPath, nil, structural.Through)
		return
	}
	if len(structural.Paths) > 0 {
		c.Trees.invalidateTrees(rootPath, structural.Paths, structural.Through)
	}
}

// requestReconcile asks for root's next generation. A full request re-walks
// the tree; otherwise the pending changes decide what is reconciled.
func (c *Catalog) requestReconcile(projectID string, root Root, full bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	rec := c.records[rootKey(projectID, root)]
	if rec == nil {
		return
	}
	rec.stale = true
	if full {
		rec.fullReconcile = true
		rec.dirtyPaths = nil
	}
}

func (c *Catalog) markRootStale(rootPath string, advanceRevision bool, paths ...string) string {
	if c == nil {
		return ""
	}
	rootPath = cleanAbs(rootPath)
	if rootPath == "" {
		return ""
	}
	c.mu.Lock()
	for _, rec := range c.records {
		for _, root := range rec.roots {
			// A subtree generation hears its attached root's changes below it.
			changed, relevant := treeChangesForKnownPlaces(rootPath, root.Path, c.Trees.places.known(root.Path), paths)
			if !relevant {
				continue
			}
			if len(changed) == 0 {
				rec.stale = true
				rec.fullReconcile = true
				rec.dirtyPaths = nil
			} else if !rec.fullReconcile {
				// Unobserved descendants do not invalidate this generation. A walk
				// in flight keeps every path: its boundaries are not known yet.
				observed := changed
				if rec.build == nil {
					observed = rec.snapshot.observedChanges(root, changed)
				}
				if len(observed) == 0 {
					break
				}
				rec.stale = true
				if rec.dirtyPaths == nil {
					rec.dirtyPaths = map[string]struct{}{}
				}
				for _, changed := range observed {
					if len(rec.dirtyPaths) >= maxPendingTreePaths {
						rec.fullReconcile = true
						rec.dirtyPaths = nil
						break
					}
					rec.dirtyPaths[changed] = struct{}{}
				}
			} else {
				rec.stale = true
			}
			if advanceRevision {
				rec.mustAdvanceRevision = true
			}
			break
		}
	}
	c.mu.Unlock()
	return rootPath
}

// entryOverheadBytes estimates each entry and child-index slot.
const entryOverheadBytes = 128

func (c *Catalog) evictLocked(keep string) []string {
	var evicted []string
	evicted = append(evicted, c.trimPoolLocked(keep, true, c.scopedLimit)...)
	evicted = append(evicted, c.trimPoolLocked(keep, false, c.rootLimit)...)
	if c.byteBudget > 0 {
		for c.retainedBytesLocked() > c.byteBudget {
			if paths, ok := c.evictOldestLocked(keep, scopedOnly); ok {
				evicted = append(evicted, paths...)
				continue
			}
			if paths, ok := c.evictOldestLocked(keep, anyPool); ok {
				evicted = append(evicted, paths...)
				continue
			}
			break
		}
	}
	return c.unusedEvictedPathsLocked(evicted)
}

func (c *Catalog) unusedEvictedPathsLocked(candidates []string) []string {
	if len(candidates) == 0 {
		return nil
	}
	inUse := make(map[string]struct{}, len(c.records))
	for _, rec := range c.records {
		for _, r := range rec.roots {
			inUse[cleanAbs(r.Path)] = struct{}{}
			inUse[cleanAbs(r.watchRoot())] = struct{}{}
		}
	}
	var unused []string
	seen := make(map[string]struct{}, len(candidates))
	for _, p := range candidates {
		cleaned := cleanAbs(p)
		if cleaned == "" {
			continue
		}
		if _, ok := inUse[cleaned]; ok {
			continue
		}
		if _, ok := seen[cleaned]; ok {
			continue
		}
		seen[cleaned] = struct{}{}
		unused = append(unused, cleaned)
	}
	return unused
}

func (c *Catalog) trimPoolLocked(keep string, scoped bool, limit int) []string {
	if limit <= 0 {
		return nil
	}
	pool := func() int {
		count := 0
		for _, rec := range c.records {
			if rec.scoped == scoped {
				count++
			}
		}
		return count
	}
	var evicted []string
	for pool() > limit {
		paths, ok := c.evictOldestLocked(keep, poolFilter{match: true, scoped: scoped})
		if !ok {
			return evicted
		}
		evicted = append(evicted, paths...)
	}
	return evicted
}

type poolFilter struct {
	match  bool
	scoped bool
}

var (
	anyPool    = poolFilter{}
	scopedOnly = poolFilter{match: true, scoped: true}
)

func (c *Catalog) evictOldestLocked(keep string, filter poolFilter) ([]string, bool) {
	var oldestKey string
	var oldest time.Time
	for key, rec := range c.records {
		if key == keep || rec.build != nil {
			continue
		}
		if filter.match && rec.scoped != filter.scoped {
			continue
		}
		if oldestKey == "" || rec.lastUsed.Before(oldest) {
			oldestKey, oldest = key, rec.lastUsed
		}
	}
	if oldestKey == "" {
		return nil, false
	}
	rec := c.records[oldestKey]
	var paths []string
	for _, r := range rec.roots {
		paths = append(paths, r.Path)
		if w := r.watchRoot(); w != r.Path {
			paths = append(paths, w)
		}
	}
	delete(c.records, oldestKey)
	return paths, true
}

func (c *Catalog) retainedBytesLocked() int64 {
	var total int64
	for _, rec := range c.records {
		total += rec.bytes
	}
	return total
}

// retainedBytes approximates what one published generation holds in memory.
func (s Snapshot) retainedBytes() int64 {
	var total int64
	for _, entry := range s.Entries {
		total += int64(len(entry.RootID)+len(entry.Path)+len(entry.Parent)+len(entry.Name)) + entryOverheadBytes
	}
	return total
}

func scopedRoots(roots []Root) bool {
	for _, root := range roots {
		if !root.Scoped() {
			return false
		}
	}
	return len(roots) > 0
}

func treeStoreEvictableLocked(store projectionStore) bool {
	if store.core().building {
		return false
	}
	if index, ok := store.(*indexStore); ok {
		if index.holders > 0 || index.navigation.Active() || len(index.pins.held) > 0 || index.checkpoint.Active() || index.overlays > 0 {
			return false
		}
	}
	for _, build := range store.contentBuilds() {
		select {
		case <-build.done:
		default:
			return false
		}
	}
	return true
}

// retireTreeStoreLocked rechecks all store-local admissions before retirement.
// The returned release closes the store's structures after the caller unlocks.
func retireTreeStoreLocked(store projectionStore) (bool, func()) {
	core := store.core()
	if !treeStoreEvictableLocked(store) {
		return false, func() {}
	}
	core.retired = true
	index, ok := store.(*indexStore)
	if !ok {
		return true, func() {}
	}
	if index.inventory.cancel != nil {
		index.inventory.cancel()
	}
	if index.diagCancel != nil {
		index.diagCancel()
	}
	_ = index.observations.CancelAll()
	_ = index.checkpoint.Drain()
	index.pins.drained = true
	_, navRoots := index.navigation.Drain()
	closeStructures := index.detachStructuresLocked(true)
	if len(navRoots) == 0 {
		return true, closeStructures
	}
	return true, func() {
		closeNavigationRoots(navRoots)
		closeStructures()
	}
}

// HoldRoot keeps a root's index store resident for an open view. Between reads
// a view pins nothing, so without a hold the store-count bound could retire the
// store under it; explicit root release and drain still retire a held store.
// The returned release is idempotent.
func (c *TreeStores) HoldRoot(ctx context.Context, projectID string, root Root) (func(), error) {
	var retired *indexStore
	for {
		store, err := c.indexStore(ctx, projectID, root)
		if err != nil {
			return nil, err
		}
		store.mu.Lock()
		if store.retired {
			store.mu.Unlock()
			// Eviction removes what it retires, so the next lookup opens a
			// successor; a drained catalog keeps answering the retired store.
			if store == retired {
				return nil, pagedview.ErrExpired
			}
			retired = store
			continue
		}
		store.holders++
		store.mu.Unlock()
		var once sync.Once
		return func() {
			once.Do(func() {
				store.mu.Lock()
				store.holders--
				store.mu.Unlock()
			})
		}, nil
	}
}
