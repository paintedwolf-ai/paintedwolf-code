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

type roundTouches struct {
	workerID string
	paths    map[layeredfs.QualifiedPath]string
	// holds are the reservations of writes under way, each with the job that
	// holds the file against this one.
	holds    map[layeredfs.QualifiedPath]string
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
	l.round(jobID, false).paths[path] = projectroot.DisplayPath(roots, activeRootID, path.RootID, path.Rel)
}

// reserve notes the reservation that a write under way was given. The file is a
// change of the round only once the write commits.
func (l *TouchLedger) reserve(jobID, workerID string, path layeredfs.QualifiedPath, holder string) {
	jobID = strings.TrimSpace(jobID)
	if l == nil || jobID == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.round(jobID, false)
	r.workerID = strings.TrimSpace(workerID)
	if r.holds == nil {
		r.holds = map[layeredfs.QualifiedPath]string{}
	}
	r.holds[path] = holder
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
	holder, reserved := r.holds[path]
	if !reserved {
		return "", ""
	}
	delete(r.holds, path)
	for id, other := range l.byJob {
		if id == jobID || (r.workerID != "" && other.workerID == r.workerID) {
			continue
		}
		if _, changed := other.paths[path]; changed && r.tell(id, path) {
			outcome = reservationOverlap
		}
	}
	if holder != "" && (r.tell(holder, path) || outcome != "") {
		outcome = reservationBlocked
	}
	return r.paths[path], outcome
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
