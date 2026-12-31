package workerworkspace

import (
	"cmp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/projectroot"
	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
)

// TouchLedger follows committed paths until release or rewind.
type TouchLedger struct {
	// reserving spans the stored reservation and its note here, so a release
	// never takes a file that another call of the worker is about to change.
	reserving sync.Mutex

	mu    sync.RWMutex
	byJob map[string]*roundTouches
}

// Outcomes of a write's own reservation that path_reservations has notices for.
const (
	reservationBlocked = "blocked"
	reservationOverlap = "overlap_reserved"
)

type overlap struct {
	job  string
	path layeredfs.QualifiedPath
}

// hold is one reservation of a write under way.
type hold struct {
	// holder is the job that holds the file against this one.
	holder string
	// spelling is the path as it was reserved.
	spelling string
	// added marks a stored reservation that these writes made.
	added bool
	// calls are the tool calls whose write has not landed yet.
	calls map[string]bool
}

type roundTouches struct {
	workerID string
	paths    map[layeredfs.QualifiedPath]string
	// claimed are the paths that landed under a reservation. A folder that was
	// only made is none, because several workers can make it.
	claimed map[layeredfs.QualifiedPath]bool
	// holds are the reservations of writes under way.
	holds    map[layeredfs.QualifiedPath]*hold
	told     map[overlap]bool
	complete bool
	pending  int
}

// NewTouchLedger creates an empty touch ledger.
func NewTouchLedger() *TouchLedger {
	return &TouchLedger{}
}

// BeginJob distinguishes a clean round from one resumed with no retained history.
func (l *TouchLedger) BeginJob(jobID string) {
	jobID = strings.TrimSpace(jobID)
	if l == nil || jobID == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.round(jobID, true)
}

// Only the first observation can establish coverage from the beginning.
func (l *TouchLedger) round(jobID string, fromStart bool) *roundTouches {
	if l.byJob == nil {
		l.byJob = make(map[string]*roundTouches)
	}
	if l.byJob[jobID] == nil {
		l.byJob[jobID] = &roundTouches{paths: make(map[layeredfs.QualifiedPath]string), complete: fromStart}
	}
	return l.byJob[jobID]
}

// RecordTouch records a repo-relative path written by a worker job.
func (l *TouchLedger) RecordTouch(jobID string, path layeredfs.QualifiedPath, roots []projectroot.RootRef, activeRootID string) {
	jobID = strings.TrimSpace(jobID)
	path.Rel = sessioncheckpoint.NormalizePath(path.Rel)
	if l == nil || jobID == "" || path.Rel == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.round(jobID, false)
	r.paths[path] = projectroot.DisplayPath(roots, activeRootID, path.RootID, path.Rel)
	if r.settle(path) {
		if r.claimed == nil {
			r.claimed = map[layeredfs.QualifiedPath]bool{}
		}
		r.claimed[path] = true
	}
}

// settle keeps the reservation of a write that landed or may have, and reports
// whether there is one.
func (r *roundTouches) settle(path layeredfs.QualifiedPath) bool {
	h := r.holds[path]
	if h != nil {
		h.added, h.calls = false, nil
	}
	return h != nil
}

func (l *TouchLedger) settleHold(jobID string, path layeredfs.QualifiedPath) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if r := l.byJob[strings.TrimSpace(jobID)]; r != nil {
		r.settle(path)
	}
}

// endCall forgets the call's writes that did not land and returns the paths
// that were reserved for nothing else.
func (l *TouchLedger) endCall(jobID, callID string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.byJob[strings.TrimSpace(jobID)]
	if r == nil {
		return nil
	}
	var unused []string
	for path, h := range r.holds {
		if !h.calls[callID] {
			continue
		}
		delete(h.calls, callID)
		if len(h.calls) > 0 {
			continue
		}
		delete(r.holds, path)
		if h.added {
			unused = append(unused, h.spelling)
		}
	}
	return unused
}

// reserve notes the reservation that a write under way was given. The file is a
// change of the round only once the write commits. callID is empty when nothing
// reports the end of the write; its reservation then stays with the round.
func (l *TouchLedger) reserve(jobID, workerID string, path layeredfs.QualifiedPath, given hold, callID string) {
	jobID = strings.TrimSpace(jobID)
	if l == nil || jobID == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.round(jobID, false)
	r.workerID = strings.TrimSpace(workerID)
	if r.holds == nil {
		r.holds = map[layeredfs.QualifiedPath]*hold{}
	}
	h := r.holds[path]
	if h == nil {
		h = &hold{}
		r.holds[path] = h
	}
	h.holder, h.spelling, h.added = given.holder, given.spelling, h.added || given.added
	if callID == "" {
		h.added = false
		return
	}
	if h.calls == nil {
		h.calls = map[string]bool{}
	}
	h.calls[callID] = true
}

// overlap reports, once per other round and file, that another worker holds or
// has changed the file this round just recorded. Because every round records
// before it asks, of two concurrent writers at least one is told.
func (l *TouchLedger) overlap(jobID string, path layeredfs.QualifiedPath) (display, outcome string) {
	jobID = strings.TrimSpace(jobID)
	if l == nil {
		return "", ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.byJob[jobID]
	if r == nil {
		return "", ""
	}
	h := r.holds[path]
	if h == nil {
		return "", ""
	}
	delete(r.holds, path)
	for id, other := range l.byJob {
		if id == jobID || (r.workerID != "" && other.workerID == r.workerID) {
			continue
		}
		if other.changed(path) && r.tell(id, path) {
			outcome = reservationOverlap
		}
	}
	if h.holder != "" && (r.tell(h.holder, path) || outcome != "") {
		outcome = reservationBlocked
	}
	return r.paths[path], outcome
}

// changed reports whether the round changed the path, a folder above it or
// anything below it.
func (r *roundTouches) changed(path layeredfs.QualifiedPath) bool {
	if _, ok := r.paths[path]; ok {
		return true
	}
	for own := range r.claimed {
		if own.RootID == path.RootID && (strings.HasPrefix(own.Rel, path.Rel+"/") || strings.HasPrefix(path.Rel, own.Rel+"/")) {
			return true
		}
	}
	return false
}

// tell marks another round's claim on a file and reports whether it is new.
func (r *roundTouches) tell(job string, path layeredfs.QualifiedPath) bool {
	key := overlap{job: job, path: path}
	if r.told[key] {
		return false
	}
	if r.told == nil {
		r.told = map[overlap]bool{}
	}
	r.told[key] = true
	return true
}

func (l *TouchLedger) touched(jobID string, path layeredfs.QualifiedPath) bool {
	if l == nil {
		return false
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	round := l.byJob[strings.TrimSpace(jobID)]
	if round == nil {
		return false
	}
	_, ok := round.paths[path]
	return ok
}

// BeginWorkerEffect suspends completeness until a program launch or filesystem
// change settles. A late result belongs only to the original round.
func (m *Service) BeginWorkerEffect(jobID string) func(untracked bool) {
	l := m.Touches
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	round := l.byJob[strings.TrimSpace(jobID)]
	if round == nil || !round.complete {
		return nil
	}
	round.pending++
	return func(untracked bool) {
		l.mu.Lock()
		defer l.mu.Unlock()
		round.pending--
		if untracked {
			round.complete = false
		}
	}
}

// Lookup returns known paths even when a restart or a program left a gap.
func (l *TouchLedger) Lookup(jobID string) ([]layeredfs.QualifiedPath, bool) {
	if l == nil {
		return nil, false
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	round := l.byJob[strings.TrimSpace(jobID)]
	if round == nil {
		return nil, false
	}
	var out []layeredfs.QualifiedPath
	for p := range round.paths {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b layeredfs.QualifiedPath) int {
		return cmp.Or(cmp.Compare(a.RootID, b.RootID), cmp.Compare(a.Rel, b.Rel))
	})
	return out, round.complete && round.pending == 0
}

// Paths returns display spellings for the board, never for binding a root.
func (l *TouchLedger) Paths(jobID string) []string {
	if l == nil {
		return nil
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	var paths []string
	if round := l.byJob[strings.TrimSpace(jobID)]; round != nil {
		for _, p := range round.paths {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	return paths
}

// ClearJob releases the round's paths and coverage together.
func (l *TouchLedger) ClearJob(jobID string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.byJob, strings.TrimSpace(jobID))
}
