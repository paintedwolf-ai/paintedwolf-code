package promotionstate

import (
	"path/filepath"

	"github.com/lycaon/lycaon/internal/sandbox"
)

type conflictPaths map[sandbox.ReconcilePath]struct{}

// A new preview replaces only that result's allowances. A settlement
// supplies no conflicts, leaving the other results in the session intact.
func (m *Service) SetMergeReconcilePaths(sessionID, jobID string, paths []sandbox.ReconcilePath) {
	if m == nil || sessionID == "" || jobID == "" {
		return
	}
	set := make(conflictPaths, len(paths))
	for _, p := range paths {
		if filepath.IsAbs(p.Root) && filepath.IsLocal(p.Rel) && p.Rel != "." && !sandbox.HasParentTraversal(p.Rel) {
			set[p] = struct{}{}
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	jobs, _ := m.mergeReconcile.Load(sessionID)
	if len(set) == 0 {
		delete(jobs, jobID)
		if len(jobs) == 0 {
			m.mergeReconcile.Delete(sessionID)
		}
		return
	}
	if jobs == nil {
		jobs = make(map[string]conflictPaths)
	}
	jobs[jobID] = set
	m.mergeReconcile.Store(sessionID, jobs)
}

func (m *Service) Allowed(sessionID, projectDir, relPath string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	jobs, _ := m.mergeReconcile.Load(sessionID)
	path := sandbox.ReconcilePath{Root: projectDir, Rel: relPath}
	for _, set := range jobs {
		if _, ok := set[path]; ok {
			return true
		}
	}
	return false
}
