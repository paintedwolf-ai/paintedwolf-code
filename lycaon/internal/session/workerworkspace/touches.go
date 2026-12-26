package workerworkspace

import (
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/projectroot"
	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
)

// TouchLedger follows committed paths until the job ends or is rewound.
type TouchLedger struct {
	mu    sync.RWMutex
	byJob map[string]*roundTouches
}

type roundTouches struct {
	paths     map[layeredfs.QualifiedPath]string
	complete  bool
	launching int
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

// BeginWorkerProcess suspends completeness before releasing a writable process.
// Only a proven refusal restores it. A late result belongs to the original round.
func (m *Service) BeginWorkerProcess(jobID string) func(mayHaveRun bool) {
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
	round.launching++
	return func(mayHaveRun bool) {
		l.mu.Lock()
		defer l.mu.Unlock()
		round.launching--
		if mayHaveRun {
			round.complete = false
		}
	}
}

// Lookup returns known paths even when a restart or a program left a gap.
func (l *TouchLedger) Lookup(jobID string) ([]string, bool) {
	if l == nil {
		return nil, false
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	round := l.byJob[strings.TrimSpace(jobID)]
	if round == nil {
		return nil, false
	}
	var out []string
	for _, p := range round.paths {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, round.complete && round.launching == 0
}

// Paths returns sorted touched paths for jobID.
func (l *TouchLedger) Paths(jobID string) []string {
	paths, _ := l.Lookup(jobID)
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
