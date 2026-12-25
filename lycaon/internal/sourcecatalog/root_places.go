package sourcecatalog

import (
	"os"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// PhysicalDir is a root path's resolved real directory. Only rootPlaces stores
// values of this type; every other sourcecatalog component asks rootPlaces.
type PhysicalDir string

// rootPlaces is the single in-memory owner of each root path's resolved
// physical directory. It never performs filesystem access.
type rootPlaces struct {
	mu     sync.RWMutex
	byRoot map[string]PhysicalDir
}

func (p *rootPlaces) known(rootPath string) PhysicalDir {
	if p == nil {
		return ""
	}
	cleaned := cleanAbs(rootPath)
	if cleaned == "" {
		return ""
	}
	p.mu.RLock()
	phys := p.byRoot[cleaned]
	p.mu.RUnlock()
	return phys
}

func (p *rootPlaces) key(rootPath string) string {
	if phys := p.known(rootPath); phys != "" {
		return string(phys)
	}
	return cleanAbs(rootPath)
}

func (p *rootPlaces) record(rootPath string, phys PhysicalDir) (PhysicalDir, bool) {
	if p == nil {
		return "", false
	}
	rootKey := cleanAbs(rootPath)
	physKey := PhysicalDir(cleanAbs(string(phys)))
	if rootKey == "" || physKey == "" {
		return "", false
	}
	p.mu.Lock()
	if p.byRoot == nil {
		p.byRoot = make(map[string]PhysicalDir)
	}
	old := p.byRoot[rootKey]
	if old == physKey {
		p.mu.Unlock()
		return old, false
	}
	p.byRoot[rootKey] = physKey
	p.mu.Unlock()
	return old, old != ""
}

func (p *rootPlaces) forget(rootPath string) {
	if p == nil {
		return
	}
	cleaned := cleanAbs(rootPath)
	if cleaned == "" {
		return
	}
	p.mu.Lock()
	delete(p.byRoot, cleaned)
	p.mu.Unlock()
}

func (p *rootPlaces) clear() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.byRoot = nil
	p.mu.Unlock()
}

// resolvePhysicalDir resolves rootPath's physical directory outside store and
// delivery locks. When resolution fails it reports ("", false) so an unknown
// place is never cached as known and is retried once the drive answers.
func resolvePhysicalDir(resolve func(string) (string, error), rootPath string) (PhysicalDir, bool) {
	cleaned := cleanAbs(rootPath)
	if cleaned == "" {
		return "", false
	}
	holds.filesystemCall()
	if resolve != nil {
		resolved, err := resolve(cleaned)
		if err != nil {
			return "", false
		}
		return PhysicalDir(filepath.Clean(resolved)), true
	}
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return "", false
	}
	return PhysicalDir(filepath.Clean(resolved)), true
}

func (c *TreeStores) resolvePhysicalDir(rootPath string) (PhysicalDir, bool) {
	var resolve func(string) (string, error)
	if c != nil {
		resolve = c.resolveRoot
	}
	return resolvePhysicalDir(resolve, rootPath)
}

func (c *TreeStores) knownPlace(rootPath string) PhysicalDir {
	if c == nil {
		return ""
	}
	return c.places.known(rootPath)
}

func (c *TreeStores) rootKey(rootPath string) string {
	if c == nil {
		return cleanAbs(rootPath)
	}
	return c.places.key(rootPath)
}

func (c *TreeStores) watchKey(root Root) string {
	return c.rootKey(root.watchRoot())
}

// notePhysicalPlace records a newly observed physical directory for rootPath.
// When an already-known root moved (for example a symlink was repointed), it
// notifies every subscriber so all views run a full pass against the new place.
// Must be called without holding TreeStores.mu, store.mu, Catalog.mu, or fileMu.
func (c *TreeStores) notePhysicalPlace(rootPath string, phys PhysicalDir) {
	if c == nil || phys == "" {
		return
	}
	cleaned := cleanAbs(rootPath)
	if cleaned == "" {
		return
	}
	oldPhys, moved := c.places.record(cleaned, phys)
	if !moved {
		return
	}
	newPhys := PhysicalDir(cleanAbs(string(phys)))
	if c.onPlaceMoved != nil {
		c.onPlaceMoved(cleaned, oldPhys, newPhys)
		return
	}
	c.onTreePlaceMoved(cleaned, oldPhys, newPhys)
}

func (c *TreeStores) resolveAndNotePhysicalDir(rootPath string) (PhysicalDir, bool) {
	phys, ok := c.resolvePhysicalDir(rootPath)
	if ok {
		c.notePhysicalPlace(rootPath, phys)
	}
	return phys, ok
}

// treeChangesForKnownPlaces maps eventPhys's changed paths onto indexRoot using
// the root's already-known physical directory indexPhys (falling back to the
// cleaned lexical path only while indexPhys is unknown). It never performs
// filesystem access.
func treeChangesForKnownPlaces(eventPhys, indexRoot string, indexPhys PhysicalDir, paths []string) ([]string, bool) {
	evClean := cleanAbs(eventPhys)
	if indexPhys != "" {
		return treeChangesBetweenCleaned(evClean, string(indexPhys), paths)
	}
	return treeChangesBetweenCleaned(evClean, cleanAbs(indexRoot), paths)
}

// validateObservationDirectoryInMemory checks root scope and private-tree
// exclusions using the store's already-resolved physical key without touching
// the filesystem.
func validateObservationDirectoryInMemory(root Root, rootKey, dir string) error {
	if root.Only != "" && normalizeDir(dir) != "." || root.hidden(dir) {
		return os.ErrPermission
	}
	if filepath.IsAbs(dir) || sandbox.HasParentTraversal(dir) {
		return os.ErrPermission
	}
	if repochange.IsPrivatePathByKey(rootKey, dir) {
		return os.ErrPermission
	}
	return nil
}
