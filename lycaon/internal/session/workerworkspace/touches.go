package workerworkspace

import (
	"sort"
	"strings"
	"sync"

	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
)

type overlapKey struct {
	worker string
	other  string
	path   string
}

// TouchLedger records live repo-relative paths touched by in-flight worker jobs.
type TouchLedger struct {
	mu sync.RWMutex
	// Released: ClearJob drops a job's paths when the job ends or is rewound
	// away, which is the only point at which they stop describing live work.
	byJob           map[string]map[string]struct{}            // jobID -> repo-relative paths
	byProject       map[string]map[string]map[string]struct{} // projectKey -> path -> jobIDs
	overlapNotified map[overlapKey]struct{}
}

// NewTouchLedger creates an empty touch ledger.
func NewTouchLedger() *TouchLedger {
	return &TouchLedger{byJob: make(map[string]map[string]struct{})}
}

// RecordTouch records a repo-relative path touched by a worker job.
func (l *TouchLedger) RecordTouch(jobID, relPath string) {
	l.RecordProjectTouch("", jobID, relPath)
}

// RecordProjectTouch records a repo-relative path touched by a worker job
// within projectKey (a canonical project directory or ID).
func (l *TouchLedger) RecordProjectTouch(projectKey, jobID, relPath string) {
	if l == nil {
		return
	}
	projectKey = strings.TrimSpace(projectKey)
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
	if projectKey != "" {
		if l.byProject == nil {
			l.byProject = make(map[string]map[string]map[string]struct{})
		}
		if l.byProject[projectKey] == nil {
			l.byProject[projectKey] = make(map[string]map[string]struct{})
		}
		if l.byProject[projectKey][relPath] == nil {
			l.byProject[projectKey][relPath] = make(map[string]struct{})
		}
		l.byProject[projectKey][relPath][jobID] = struct{}{}
	}
}

// OtherJobs returns sorted live worker job IDs other than jobID that have
// touched relPath in projectKey.
func (l *TouchLedger) OtherJobs(projectKey, relPath, jobID string) []string {
	if l == nil {
		return nil
	}
	projectKey = strings.TrimSpace(projectKey)
	jobID = strings.TrimSpace(jobID)
	relPath = sessioncheckpoint.NormalizePath(relPath)
	if projectKey == "" || relPath == "" {
		return nil
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	jobs := l.byProject[projectKey][relPath]
	if len(jobs) == 0 {
		return nil
	}
	var out []string
	for other := range jobs {
		if other != "" && other != jobID {
			out = append(out, other)
		}
	}
	sort.Strings(out)
	return out
}

// MarkOverlapNotified records that worker has been told about an overlap with
// other on relPath, returning true only the first time for that triple.
func (l *TouchLedger) MarkOverlapNotified(worker, other, relPath string) bool {
	if l == nil {
		return false
	}
	worker = strings.TrimSpace(worker)
	other = strings.TrimSpace(other)
	relPath = sessioncheckpoint.NormalizePath(relPath)
	if worker == "" || other == "" || worker == other || relPath == "" {
		return false
	}
	key := overlapKey{worker: worker, other: other, path: relPath}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.overlapNotified == nil {
		l.overlapNotified = make(map[overlapKey]struct{})
	}
	if _, seen := l.overlapNotified[key]; seen {
		return false
	}
	l.overlapNotified[key] = struct{}{}
	return true
}

// Paths returns sorted touched paths for jobID.
func (l *TouchLedger) Paths(jobID string) []string {
	if l == nil {
		return nil
	}
	jobID = strings.TrimSpace(jobID)
	l.mu.RLock()
	defer l.mu.RUnlock()
	paths := l.byJob[jobID]
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	for p := range paths {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// ClearJob removes all touches for a promoted or canceled worker job.
func (l *TouchLedger) ClearJob(jobID string) {
	if l == nil {
		return
	}
	jobID = strings.TrimSpace(jobID)
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.byJob, jobID)
	for proj, byPath := range l.byProject {
		for path, jobs := range byPath {
			delete(jobs, jobID)
			if len(jobs) == 0 {
				delete(byPath, path)
			}
		}
		if len(byPath) == 0 {
			delete(l.byProject, proj)
		}
	}
	for key := range l.overlapNotified {
		if key.worker == jobID || key.other == jobID {
			delete(l.overlapNotified, key)
		}
	}
}
