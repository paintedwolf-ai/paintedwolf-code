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
	// next is the single coalesced follower check that starts after this check
	// finishes, ensuring callers needing fresh proof wait for a check that
	// began after their question while holding at most one goroutine per root.
	next *placeCheck
}

type placeStamp struct {
	root  uint64
	watch uint64
}

func (s placeStamp) valid() bool { return s.root != 0 && s.watch != 0 }

// rootPlaces is the single in-memory owner of each root path's resolved
// physical directory. It never performs filesystem access.
type rootPlaces struct {
	mu        sync.RWMutex
	gen       uint64
	nextStamp uint64
	byRoot    map[string]PhysicalDir
	stamps    map[string]uint64
	checking  map[string]*placeCheck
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

func (p *rootPlaces) recordLocked(rootKey string, physKey PhysicalDir) (PhysicalDir, bool) {
	if p.byRoot == nil {
		p.byRoot = make(map[string]PhysicalDir)
	}
	if p.stamps == nil {
		p.stamps = make(map[string]uint64)
	}
	old := p.byRoot[rootKey]
	if old == physKey {
		return old, false
	}
	p.byRoot[rootKey] = physKey
	p.nextStamp++
	p.stamps[rootKey] = p.nextStamp
	return old, old != ""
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
	old, moved := p.recordLocked(rootKey, physKey)
	p.mu.Unlock()
	return old, moved
}

func (p *rootPlaces) stamp(rootPath string) uint64 {
	if p == nil {
		return 0
	}
	cleaned := cleanAbs(rootPath)
	if cleaned == "" {
		return 0
	}
	p.mu.RLock()
	st := p.stamps[cleaned]
	p.mu.RUnlock()
	return st
}

func (p *rootPlaces) rootStamp(root Root) placeStamp {
	if p == nil {
		return placeStamp{}
	}
	return placeStamp{
		root:  p.stamp(root.Path),
		watch: p.stamp(root.watchRoot()),
	}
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
	delete(p.stamps, cleaned)
	active := p.checking[cleaned]
	delete(p.checking, cleaned)
	p.mu.Unlock()
	if active != nil && active.next != nil {
		close(active.next.done)
		active.next = nil
	}
}

func (c *TreeStores) forgetUnusedPlaces(paths []string) {
	if c == nil || len(paths) == 0 {
		return
	}
	for _, raw := range paths {
		cleaned := cleanAbs(raw)
		if cleaned == "" {
			continue
		}
		inUse := false
		c.mu.Lock()
		for _, st := range c.trees {
			core := st.core()
			if cleanAbs(core.root.Path) == cleaned || cleanAbs(core.root.watchRoot()) == cleaned {
				inUse = true
				break
			}
		}
		c.mu.Unlock()
		if inUse {
			continue
		}
		if c.decl != nil && c.decl.HasRootPath(cleaned) {
			continue
		}
		if c.hasLiteralCacheRoot != nil && c.hasLiteralCacheRoot(cleaned) {
			continue
		}
		c.places.forget(cleaned)
	}
}

func (p *rootPlaces) clear() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.gen++
	oldChecking := p.checking
	p.byRoot = nil
	p.stamps = nil
	p.checking = nil
	p.mu.Unlock()
	for _, active := range oldChecking {
		if active != nil && active.next != nil {
			close(active.next.done)
			active.next = nil
		}
	}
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

// ensureCheck schedules or joins a link resolution for rootPath with at most
// one running check and one coalesced follower check per folder, running on a
// single goroutine so a hung drive never accumulates extra goroutines.
//
// When needFresh is true (ObserveWithin), a check that was already running
// before the call may have read the symlink before the question; callers wait
// on the single follower check that starts after the running check ends.
// When needFresh is false (CurrentSettled), any running or waiting check
// suffices and no follower is queued.
func (p *rootPlaces) ensureCheck(
	rootPath string,
	needFresh bool,
	resolve func(string) (PhysicalDir, bool),
	onMoved func(string, PhysicalDir, PhysicalDir),
) *placeCheck {
	if p == nil || resolve == nil {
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
		if !needFresh {
			p.mu.Unlock()
			return active
		}
		if active.next == nil {
			active.next = &placeCheck{done: make(chan struct{})}
		}
		follower := active.next
		p.mu.Unlock()
		return follower
	}
	gen := p.gen
	check := &placeCheck{done: make(chan struct{})}
	p.checking[cleaned] = check
	p.mu.Unlock()
	go p.runCheck(gen, cleaned, check, resolve, onMoved)
	return check
}

func (p *rootPlaces) runCheck(
	gen uint64,
	cleaned string,
	check *placeCheck,
	resolve func(string) (PhysicalDir, bool),
	onMoved func(string, PhysicalDir, PhysicalDir),
) {
	for check != nil {
		phys, ok := resolve(cleaned)
		var (
			stillActive bool
			oldPhys     PhysicalDir
			newPhys     PhysicalDir
			moved       bool
			next        *placeCheck
		)
		p.mu.Lock()
		stillActive = p.gen == gen && p.checking[cleaned] == check
		if stillActive {
			if ok {
				physKey := PhysicalDir(cleanAbs(string(phys)))
				if physKey != "" {
					oldPhys, moved = p.recordLocked(cleaned, physKey)
					if moved {
						newPhys = physKey
					}
				}
			}
			next = check.next
			check.next = nil
			if next != nil {
				p.checking[cleaned] = next
			} else {
				delete(p.checking, cleaned)
			}
		}
		p.mu.Unlock()

		if stillActive && moved && onMoved != nil {
			onMoved(cleaned, oldPhys, newPhys)
		}

		check.ok = stillActive && ok
		close(check.done)
		if !stillActive {
			return
		}
		check = next
	}
}

func (p *rootPlaces) physicalKey(rootPath string) repochange.PhysicalKey {
	return repochange.PhysicalKey(p.key(rootPath))
}

func (p *rootPlaces) watchPhysicalKey(root Root) repochange.PhysicalKey {
	return p.physicalKey(root.watchRoot())
}

func (p *rootPlaces) watchRegistrationKey(root Root) repochange.WatchKey {
	return repochange.WatchKey(cleanAbs(root.watchRoot()))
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

// startCheck triggers an asynchronous resolution of root's physical directory
// without waiting or holding store locks if no check is already running.
func (p *rootPlaces) startCheck(root Root, resolve func(string) (PhysicalDir, bool), onMoved func(string, PhysicalDir, PhysicalDir)) {
	if p == nil || resolve == nil {
		return
	}
	p.ensureCheck(root.Path, false, resolve, onMoved)
	if watchRoot := root.watchRoot(); watchRoot != root.Path {
		p.ensureCheck(watchRoot, false, resolve, onMoved)
	}
}

type placeVerification uint8

const (
	placesNotAsked placeVerification = iota
	placesProven
	placesFailed
)

// resolveWithin waits within ctx for a resolution that began after this call
// for each root's physical directory (and watch root when different), outside
// every lock.
func (p *rootPlaces) resolveWithin(
	ctx context.Context,
	roots []Root,
	resolve func(string) (PhysicalDir, bool),
	onMoved func(string, PhysicalDir, PhysicalDir),
) placeVerification {
	if p == nil || resolve == nil {
		return placesProven
	}
	checks := make([]*placeCheck, 0, len(roots))
	for _, root := range roots {
		if ch := p.ensureCheck(root.Path, true, resolve, onMoved); ch != nil {
			checks = append(checks, ch)
		}
		if watchRoot := root.watchRoot(); watchRoot != root.Path {
			if ch := p.ensureCheck(watchRoot, true, resolve, onMoved); ch != nil {
				checks = append(checks, ch)
			}
		}
	}
	result := placesProven
	for _, ch := range checks {
		select {
		case <-ch.done:
			if !ch.ok {
				result = placesFailed
			}
		case <-ctx.Done():
			return placesFailed
		}
	}
	return result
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

func notifyTreePlaceMoved(c *TreeStores, cleaned string, oldPhys, newPhys PhysicalDir) {
	if c == nil {
		return
	}
	if c.onPlaceMoved != nil {
		c.onPlaceMoved(cleaned, oldPhys, newPhys)
		return
	}
	c.onTreePlaceMoved(cleaned, oldPhys, newPhys)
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
	notifyTreePlaceMoved(c, cleaned, oldPhys, PhysicalDir(cleanAbs(string(phys))))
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
