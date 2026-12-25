package sourcecatalog

import (
	"path/filepath"
	"sync"
)

// rootPlaces records each registered root's physical directory outside store
// and delivery locks. Comparing an event root against open stores is then pure
// in-memory work with no filesystem access under TreeStores.mu, Catalog.mu,
// literalIndexCache.fileMu, or declindex.Manager.mu, and none during
// synchronous event delivery.
//
// Renewal: a root's physical place is read once when the root is registered
// outside locks. If a symlink in a root's path changes later, ReleaseTreeRoot,
// ClearTreeStores, and InvalidateProject drop the cached entry so the next
// registration resolves the new target, and full background refreshes renew
// the entry outside store locks.
type rootPlaces struct {
	mu      sync.RWMutex
	byPath  map[string]string
	resolve func(string) (string, error)
}

func newRootPlaces() *rootPlaces {
	return &rootPlaces{byPath: make(map[string]string)}
}

func (p *rootPlaces) resolvePath(cleaned string) string {
	holds.filesystemCall()
	if p != nil && p.resolve != nil {
		if resolved, err := p.resolve(cleaned); err == nil {
			return filepath.Clean(resolved)
		}
		return cleaned
	}
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	return cleaned
}

// register resolves rootPath once outside store locks and records its physical
// directory. Callers must not hold TreeStores.mu, Catalog.mu, or fileMu.
func (p *rootPlaces) register(rootPath string) string {
	cleaned := cleanAbs(rootPath)
	if cleaned == "" || p == nil {
		return cleaned
	}
	p.mu.RLock()
	if phys, ok := p.byPath[cleaned]; ok {
		p.mu.RUnlock()
		return phys
	}
	p.mu.RUnlock()

	phys := p.resolvePath(cleaned)

	p.mu.Lock()
	if p.byPath == nil {
		p.byPath = make(map[string]string)
	}
	p.byPath[cleaned] = phys
	p.mu.Unlock()
	return phys
}

func (p *rootPlaces) registerRoot(root Root) {
	if p == nil {
		return
	}
	p.register(root.Path)
	if root.Within != "" {
		p.register(root.Within)
	}
}

func (p *rootPlaces) registerRoots(roots []Root) {
	if p == nil {
		return
	}
	for _, root := range roots {
		p.registerRoot(root)
	}
}

// refresh re-resolves rootPath outside store locks and updates the cached
// physical directory.
func (p *rootPlaces) refresh(rootPath string) string {
	cleaned := cleanAbs(rootPath)
	if cleaned == "" || p == nil {
		return cleaned
	}
	phys := p.resolvePath(cleaned)
	p.mu.Lock()
	if p.byPath == nil {
		p.byPath = make(map[string]string)
	}
	p.byPath[cleaned] = phys
	p.mu.Unlock()
	return phys
}

// lookup returns the registered physical directory for rootPath, or its cleaned
// lexical path when unregistered. It never performs filesystem access.
func (p *rootPlaces) lookup(rootPath string) string {
	cleaned := cleanAbs(rootPath)
	if cleaned == "" || p == nil {
		return cleaned
	}
	p.mu.RLock()
	phys := p.byPath[cleaned]
	p.mu.RUnlock()
	if phys != "" {
		return phys
	}
	return cleaned
}

// forget drops rootPath's cached physical directory so the next registration
// resolves it again.
func (p *rootPlaces) forget(rootPath string) {
	cleaned := cleanAbs(rootPath)
	if cleaned == "" || p == nil {
		return
	}
	p.mu.Lock()
	delete(p.byPath, cleaned)
	p.mu.Unlock()
}

// clear drops all cached physical directories.
func (p *rootPlaces) clear() {
	if p == nil {
		return
	}
	p.mu.Lock()
	clear(p.byPath)
	p.mu.Unlock()
}

// treeChangesForRoot maps eventRoot's changed paths onto indexRoot using only
// cleaned lexical paths and previously registered physical places. It never
// performs filesystem access.
func (p *rootPlaces) treeChangesForRoot(eventRoot, indexRoot string, paths []string) ([]string, bool) {
	evClean, idxClean := cleanAbs(eventRoot), cleanAbs(indexRoot)
	if out, ok := treeChangesBetweenCleaned(evClean, idxClean, paths); ok {
		return out, true
	}
	evPhys, idxPhys := p.lookup(evClean), p.lookup(idxClean)
	if evPhys == "" || idxPhys == "" || (evPhys == evClean && idxPhys == idxClean) {
		return nil, false
	}
	return treeChangesBetweenCleaned(evPhys, idxPhys, paths)
}
