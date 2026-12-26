package workerworkspace

import (
	"sort"
	"strings"
	"sync"

	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
)

// TouchLedger records live repo-relative paths written by in-flight worker jobs.
type TouchLedger struct {
	mu sync.RWMutex
	// Released: ClearJob drops a job's paths when the job ends or is rewound
	// away, which is the only point at which they stop describing live work.
	byJob map[string]map[string]struct{} // jobID -> repo-relative paths
	// complete records jobs this ledger has followed since the round began.
	// A write recorded after a restart without BeginJob adds to byJob without
	// marking the job complete, so readers report known writes plus a gap.
	complete map[string]bool
}

// NewTouchLedger creates an empty touch ledger.
func NewTouchLedger() *TouchLedger {
	return &TouchLedger{
		byJob:    make(map[string]map[string]struct{}),
		complete: make(map[string]bool),
	}
}

// BeginJob marks that this ledger is following jobID from the start of its round,
// so a running round with zero writes is distinguished from an unknown or cleared one.
func (l *TouchLedger) BeginJob(jobID string) {
	if l == nil {
		return
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byJob == nil {
		l.byJob = make(map[string]map[string]struct{})
	}
	if l.complete == nil {
		l.complete = make(map[string]bool)
	}
	if _, exists := l.byJob[jobID]; !exists {
		l.byJob[jobID] = make(map[string]struct{})
	}
	l.complete[jobID] = true
}

// RecordTouch records a repo-relative path written by a worker job.
func (l *TouchLedger) RecordTouch(jobID, relPath string) {
	if l == nil {
		return
	}
	jobID = strings.TrimSpace(jobID)
	relPath = sessioncheckpoint.NormalizePath(relPath)
	if jobID == "" || relPath == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byJob == nil {
		l.byJob = make(map[string]map[string]struct{})
	}
	if l.byJob[jobID] == nil {
		l.byJob[jobID] = make(map[string]struct{})
	}
	l.byJob[jobID][relPath] = struct{}{}
}

// Lookup returns sorted written paths for jobID and whether this ledger has
// followed jobID since the round began.
func (l *TouchLedger) Lookup(jobID string) ([]string, bool) {
	if l == nil {
		return nil, false
	}
	jobID = strings.TrimSpace(jobID)
	l.mu.RLock()
	defer l.mu.RUnlock()
	paths := l.byJob[jobID]
	complete := l.complete[jobID]
	if len(paths) == 0 {
		return nil, complete
	}
	out := make([]string, 0, len(paths))
	for p := range paths {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, complete
}

// Paths returns sorted touched paths for jobID.
func (l *TouchLedger) Paths(jobID string) []string {
	paths, _ := l.Lookup(jobID)
	return paths
}

// ClearJob removes all touches and completeness tracking for a promoted,
// canceled, or rewound worker job.
func (l *TouchLedger) ClearJob(jobID string) {
	if l == nil {
		return
	}
	jobID = strings.TrimSpace(jobID)
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.byJob, jobID)
	delete(l.complete, jobID)
}
