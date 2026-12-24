package pathnotice

import (
	"io/fs"
	"os"
	"sync"

	"github.com/lycaon/lycaon/internal/descriptors"
)

// process is the one place that follows paths for the whole app, so the limits
// hold across every caller.
var process = &hub{entries: make(map[string]*entry), byID: make(map[int]map[*entry]struct{})}

type hub struct {
	mu      sync.Mutex
	kernel  *kernel
	entries map[string]*entry
	// used counts the entries that each share follows.
	used [shareCount]int
	// byID groups the entries that share a kernel registration: Linux gives
	// two paths of one file the same one.
	byID map[int]map[*entry]struct{}
}

type entry struct {
	path  string
	id    int
	info  fs.FileInfo
	lease *descriptors.Lease
	sets  map[*Set]struct{}
}

func (e *entry) heldBy(share Share) bool {
	for set := range e.sets {
		if set.share == share {
			return true
		}
	}
	return false
}

func (h *hub) arm(s *Set, path string, info fs.FileInfo) (added bool, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.entries[path]
	if e != nil && !os.SameFile(e.info, info) {
		// Something else now has this name, and the old entry would stay silent.
		for set := range e.sets {
			if set != s {
				defer set.notify(path)
			}
		}
		h.drop(e)
		e = nil
	}
	counted := e != nil && e.heldBy(s.share)
	if !counted && h.used[s.share] >= limits[s.share] {
		return false, ErrLimit
	}
	if e == nil {
		if e, err = h.open(path); err != nil {
			return false, err
		}
	}
	if !counted {
		h.used[s.share]++
	}
	_, followed := e.sets[s]
	e.sets[s] = struct{}{}
	s.paths[path] = s.round
	return !followed, nil
}

func (h *hub) open(path string) (*entry, error) {
	if h.kernel == nil {
		k, err := newKernel()
		if err != nil {
			return nil, err
		}
		h.kernel = k
		go k.run(func(id int, gone bool) { h.changed(k, id, gone) })
	}
	id, info, lease, err := h.kernel.add(path)
	if err != nil {
		h.stopIfIdle()
		return nil, err
	}
	e := &entry{path: path, id: id, info: info, lease: lease, sets: make(map[*Set]struct{})}
	h.entries[path] = e
	if h.byID[id] == nil {
		h.byID[id] = make(map[*entry]struct{})
	}
	h.byID[id][e] = struct{}{}
	return e, nil
}

// leave ends s's interest in e. It requires h.mu.
func (h *hub) leave(s *Set, e *entry) {
	delete(s.paths, e.path)
	delete(e.sets, s)
	if !e.heldBy(s.share) {
		h.used[s.share]--
	}
}

// drop forgets e for every set. It requires h.mu.
func (h *hub) drop(e *entry) {
	delete(h.entries, e.path)
	for set := range e.sets {
		h.leave(set, e)
	}
	delete(h.byID[e.id], e)
	if len(h.byID[e.id]) == 0 {
		delete(h.byID, e.id)
		h.kernel.remove(e.id, e.lease)
	}
	h.stopIfIdle()
}

func (h *hub) stopIfIdle() {
	if len(h.entries) == 0 && h.kernel != nil {
		h.kernel.stop()
		h.kernel = nil
	}
}

func (h *hub) keep(s *Set) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.release(s, func(round uint64) bool { return round == s.round })
	s.round++
}

func (h *hub) close(s *Set) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.release(s, func(uint64) bool { return false })
}

func (h *hub) release(s *Set, keep func(round uint64) bool) {
	for path, round := range s.paths {
		if keep(round) {
			continue
		}
		e := h.entries[path]
		h.leave(s, e)
		if len(e.sets) == 0 {
			h.drop(e)
		}
	}
}

// changed passes on one kernel notice. A path that is gone is dropped, so that
// the caller's next Arm follows whatever has its name then. lostAll means that
// the kernel dropped notices, so any path may have changed.
func (h *hub) changed(from *kernel, id int, gone bool) {
	type notice struct {
		set  *Set
		path string
	}
	var notices []notice
	h.mu.Lock()
	if h.kernel == from {
		affected := h.byID[id]
		if id == lostAll {
			affected = make(map[*entry]struct{}, len(h.entries))
			for _, e := range h.entries {
				affected[e] = struct{}{}
			}
		}
		for e := range affected {
			for set := range e.sets {
				notices = append(notices, notice{set, e.path})
			}
			if gone {
				h.drop(e)
			}
		}
	}
	h.mu.Unlock()
	for _, n := range notices {
		n.set.notify(n.path)
	}
}

const lostAll = -1
