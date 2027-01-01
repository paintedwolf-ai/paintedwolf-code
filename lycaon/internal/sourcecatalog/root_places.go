package sourcecatalog

import (
	"maps"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/repochange"
)

// rootPlaces says where roots lie on disk with their links resolved, which is how
// watches count changes. Only learn reads the disk, and nobody calls it with a lock
// held: a root whose disk does not answer then keeps only its own readers waiting.
type rootPlaces struct {
	mu    sync.Mutex
	known map[string]string
	// resolve reads the disk; nil uses the system's.
	resolve func(string) string
}

// learn resolves path again. Every opening of a root and every pass over it begins
// here.
func (p *rootPlaces) learn(path string) string {
	if path == "" {
		return ""
	}
	resolve := p.resolve
	if resolve == nil {
		resolve = repochange.PhysicalRoot
	}
	place := resolve(path)
	if place == "" {
		place = path
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.known == nil {
		p.known = make(map[string]string)
	}
	p.known[path] = place
	return place
}

// of is where path was last seen, or path itself before anybody looked.
func (p *rootPlaces) of(path string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if place, ok := p.known[path]; ok {
		return place
	}
	return path
}

// forget drops root and the trees inside it.
func (p *rootPlaces) forget(root string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	maps.DeleteFunc(p.known, func(path, _ string) bool {
		return path == root || strings.HasPrefix(path, strings.TrimSuffix(root, "/")+"/")
	})
}

// changesBelow maps paths reported for the root eventRoot, which lies at eventPlace,
// to the tree at indexRoot, and reports whether they concern it.
func (p *rootPlaces) changesBelow(eventRoot, eventPlace, indexRoot string, paths []string) ([]string, bool) {
	eventRoot, indexRoot = cleanAbs(eventRoot), cleanAbs(indexRoot)
	if out, ok := treeChangesBetweenCleaned(eventRoot, indexRoot, paths); ok {
		return out, true
	}
	return treeChangesBetweenCleaned(eventPlace, p.of(indexRoot), paths)
}

// currentEpoch is the newest change accepted for the store's tree.
func (s *storeCore) currentEpoch() repochange.Epoch {
	return repochange.CurrentEpochByKey(s.placeOf(s.root.Path))
}

// delivery is the end of a change on its way that may touch the store, or nil.
func (s *storeCore) delivery() <-chan struct{} {
	return repochange.DeliveryByKey(s.placeOf(s.root.watchRoot()), s.placeOf(s.root.Path))
}

func (s *storeCore) placeOf(path string) string {
	if s.stores == nil {
		return path
	}
	return s.stores.places.of(path)
}

// learnPlaces resolves the folders by which the changes of root are counted.
func (c *TreeStores) learnPlaces(root Root) {
	c.places.learn(root.Path)
	if root.Scoped() {
		c.places.learn(root.Within)
	}
}

// movedLocked reports whether the root lies elsewhere than when the last pass began:
// what the store holds is then about another folder.
func (s *storeCore) movedLocked() bool {
	return s.place != "" && s.place != s.placeOf(s.root.Path)
}
