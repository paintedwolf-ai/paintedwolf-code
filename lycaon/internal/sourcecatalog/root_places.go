package sourcecatalog

import (
	"context"
	"os"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// PhysicalDir is a root path's resolved real directory. Only rootPlaces stores
// values of this type; every other sourcecatalog component asks rootPlaces.
type PhysicalDir string

type placeCheck struct {
	done chan struct{}
	ok   bool
}

// rootPlaces is the single in-memory owner of each root path's resolved
// physical directory. It never performs filesystem access.
type rootPlaces struct {
	mu       sync.RWMutex
	byRoot   map[string]PhysicalDir
	checking map[string]*placeCheck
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
	p.checking = nil
	p.mu.Unlock()
}

// isBehindLink reports whether rootPath's resolved physical directory is
// unknown or differs from rootPath itself (so an unwatched symlink sits in
// rootPath and can be repointed without a change event).
func (p *rootPlaces) isBehindLink(rootPath string) bool {
	cleaned := cleanAbs(rootPath)
	if cleaned == "" {
		return false
	}
	phys := p.known(cleaned)
	return phys == "" || string(phys) != cleaned
}

// ensureCheck returns the single in-flight resolution for rootPath, starting
// one outside every lock if none is running. Both CurrentSettled (non-blocking)
// and ObserveWithin (bounded by its deadline) share this single check so a
// hung drive never accumulates extra goroutines.
func (p *rootPlaces) ensureCheck(rootPath string, resolveAndNote func(string) (PhysicalDir, bool)) *placeCheck {
	if p == nil || resolveAndNote == nil {
		return nil
	}
	cleaned := cleanAbs(rootPath)
	if cleaned == "" {
		return nil
	}
	p.mu.Lock()
	if p.checking == nil {
		p.checking = make(map[string]*placeCheck)
	}
	if active := p.checking[cleaned]; active != nil {
		p.mu.Unlock()
		return active
	}
	check := &placeCheck{done: make(chan struct{})}
	p.checking[cleaned] = check
	p.mu.Unlock()
	go func() {
		_, ok := resolveAndNote(cleaned)
		check.ok = ok
		p.mu.Lock()
		if p.checking[cleaned] == check {
			delete(p.checking, cleaned)
		}
		p.mu.Unlock()
		close(check.done)
	}()
	return check
}

func (p *rootPlaces) watchKey(root Root) string {
	return p.key(root.watchRoot())
}

// needsLinkCheck reports whether root (or its watch root) sits behind an
// unwatched symlink whose target could be repointed without a change event.
func (p *rootPlaces) needsLinkCheck(root Root) bool {
	if p == nil {
		return false
	}
	if p.isBehindLink(root.Path) {
		return true
	}
	if watchRoot := root.watchRoot(); watchRoot != root.Path {
		return p.isBehindLink(watchRoot)
	}
	return false
}

// startCheck triggers the single shared asynchronous resolution of root's
// physical directory without waiting or holding store locks.
func (p *rootPlaces) startCheck(root Root, resolveAndNote func(string) (PhysicalDir, bool)) {
	if p == nil || resolveAndNote == nil {
		return
	}
	p.ensureCheck(root.Path, resolveAndNote)
	if watchRoot := root.watchRoot(); watchRoot != root.Path {
		p.ensureCheck(watchRoot, resolveAndNote)
	}
}

// resolveWithin waits within ctx for the single shared resolution of each
// root's physical directory (and watch root when different), outside every lock.
func (p *rootPlaces) resolveWithin(ctx context.Context, roots []Root, resolveAndNote func(string) (PhysicalDir, bool)) bool {
	if p == nil || resolveAndNote == nil {
		return true
	}
	checks := make([]*placeCheck, 0, len(roots))
	for _, root := range roots {
		if ch := p.ensureCheck(root.Path, resolveAndNote); ch != nil {
			checks = append(checks, ch)
		}
		if watchRoot := root.watchRoot(); watchRoot != root.Path {
			if ch := p.ensureCheck(watchRoot, resolveAndNote); ch != nil {
				checks = append(checks, ch)
			}
		}
	}
	okAll := true
	for _, ch := range checks {
		select {
		case <-ch.done:
			if !ch.ok {
				okAll = false
			}
		case <-ctx.Done():
			return false
		}
	}
	return okAll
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
