package workerworkspace

import (
	"sort"
	"strings"
	"sync"

	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
)

type touchFileKey struct {
	rootID string
	path   string
}

type overlapKey struct {
	worker string
	other  string
	file   touchFileKey
}

// TouchLedger records live repo-relative paths touched by in-flight worker jobs.
type TouchLedger struct {
	mu sync.RWMutex
	// Released: ClearJob drops a job's paths when the job ends or is rewound
	// away, which is the only point at which they stop describing live work.
	byJob           map[string]map[string]struct{}                  // jobID -> repo-relative paths
	byProject       map[string]map[touchFileKey]map[string]struct{} // projectID -> (rootID, exactPath) -> jobIDs
	overlapNotified map[overlapKey]struct{}
}

// NewTouchLedger creates an empty touch ledger.
func NewTouchLedger() *TouchLedger {
	return &TouchLedger{byJob: make(map[string]map[string]struct{})}
}

// RecordTouch records a repo-relative path touched by a worker job.
func (l *TouchLedger) RecordTouch(jobID, relPath string) {
	l.RecordTouchAndOthers("", "", relPath, jobID)
}

// RecordTouchAndOthers atomically records jobID touching (rootID, exactPath)
// within projectID and returns the sorted live worker job IDs other than jobID
// that have already touched that same file in projectID.
func (l *TouchLedger) RecordTouchAndOthers(projectID, rootID, exactPath, jobID string) []string {
	if l == nil {
		return nil
	}
	projectID = strings.TrimSpace(projectID)
	rootID = strings.TrimSpace(rootID)
	jobID = strings.TrimSpace(jobID)
	exactPath = sessioncheckpoint.NormalizePath(exactPath)
	if jobID == "" || exactPath == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byJob == nil {
		l.byJob = make(map[string]map[string]struct{})
	}
	if l.byJob[jobID] == nil {
		l.byJob[jobID] = make(map[string]struct{})
	}
	l.byJob[jobID][exactPath] = struct{}{}
	if projectID == "" {
		return nil
	}
	fileKey := touchFileKey{rootID: rootID, path: exactPath}
	if l.byProject == nil {
		l.byProject = make(map[string]map[touchFileKey]map[string]struct{})
	}
	if l.byProject[projectID] == nil {
		l.byProject[projectID] = make(map[touchFileKey]map[string]struct{})
	}
	jobs := l.byProject[projectID][fileKey]
	var others []string
	for other := range jobs {
		if other != "" && other != jobID {
			others = append(others, other)
		}
	}
	if jobs == nil {
		jobs = make(map[string]struct{})
		l.byProject[projectID][fileKey] = jobs
	}
	jobs[jobID] = struct{}{}
	sort.Strings(others)
	return others
}

// MarkOverlapNotified records that worker has been told about an overlap with
// other on (rootID, exactPath), returning true only the first time for that
// triple.
func (l *TouchLedger) MarkOverlapNotified(worker, other, rootID, exactPath string) bool {
	if l == nil {
		return false
	}
	worker = strings.TrimSpace(worker)
	other = strings.TrimSpace(other)
	rootID = strings.TrimSpace(rootID)
	exactPath = sessioncheckpoint.NormalizePath(exactPath)
	if worker == "" || other == "" || worker == other || exactPath == "" {
		return false
	}
	key := overlapKey{worker: worker, other: other, file: touchFileKey{rootID: rootID, path: exactPath}}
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
