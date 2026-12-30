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

type overlap struct {
	other string
	path  layeredfs.QualifiedPath
}
type roundTouches struct {
	projectID string
	notified  map[overlap]bool
	holds     map[string]string
	paths     map[layeredfs.QualifiedPath]string
	complete  bool
	pending   int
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
	l.record(jobID, path, roots, activeRootID, "", false)
}

// reserve tracks only the outcome of the reservation. A file becomes a
// private change only once its write commits.
func (l *TouchLedger) reserve(jobID, display, holder string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.round(jobID, false)
	if r.holds == nil {
		r.holds = map[string]string{}
	}
	r.holds[display] = holder
}

// record publishes the committed path and checks other rounds under the same
// lock. At least one of two concurrent writers will see the other.
func (l *TouchLedger) record(jobID string, path layeredfs.QualifiedPath, roots []projectroot.RootRef, activeRootID, projectID string, canTell bool) (display, outcome string) {
	jobID = strings.TrimSpace(jobID)
	path.Rel = sessioncheckpoint.NormalizePath(path.Rel)
	if l == nil || jobID == "" || path.Rel == "" {
		return "", ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.round(jobID, false)
	display = projectroot.DisplayPath(roots, activeRootID, path.RootID, path.Rel)
	r.paths[path] = display
	if projectID == "" {
		return display, ""
	}
	r.projectID = projectID
	key := sessioncheckpoint.NormalizePath(display)
	holder, reserved := r.holds[key]
	delete(r.holds, key)
	if !canTell || !reserved {
		return display, ""
	}
	if r.notified == nil {
		r.notified = map[overlap]bool{}
	}
	for id, other := range l.byJob {
		if id == jobID || other.projectID != projectID || other.paths[path] == "" {
			continue
		}
		notice := overlap{other: id, path: path}
		if !r.notified[notice] {
			r.notified[notice] = true
			outcome = "overlap_reserved"
		}
	}
	if holder != "" && holder != jobID {
		notice := overlap{other: holder, path: path}
		if outcome != "" || !r.notified[notice] {
			r.notified[notice] = true
			outcome = "blocked"
		}
	}
	return display, outcome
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
