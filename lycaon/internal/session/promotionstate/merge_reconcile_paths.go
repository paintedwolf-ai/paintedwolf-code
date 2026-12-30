package promotionstate

import (
	"context"
	"errors"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/pkg/api"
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

func (m *Service) Conflicts(sessionID, projectDir, relPath string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	jobs, _ := m.mergeReconcile.Load(sessionID)
	path := sandbox.ReconcilePath{Root: projectDir, Rel: relPath}
	var ids []string
	for id, set := range jobs {
		if _, ok := set[path]; ok {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// A later round can settle an earlier result. A preview alone never
// authorizes a write after the result was landed, rejected or shelved.
type ConflictWrites struct {
	Previews *Service
	ReadTask func(context.Context, string) (*api.WorkerTask, bool, error)
}

func (w ConflictWrites) Allowed(ctx context.Context, sessionID, projectDir, relPath string) (bool, error) {
	var readErr error
	for _, id := range w.Previews.Conflicts(sessionID, projectDir, relPath) {
		task, ok, err := w.ReadTask(ctx, id)
		if err != nil {
			readErr = errors.Join(readErr, err)
			continue
		}
		if !ok || task == nil || task.ParentSessionID != sessionID || task.MergeStatus != api.WorkerMergeStatusPending {
			continue
		}
		if task.ResultDisposition == api.WorkerResultOpen || (task.WorkerRecordID == "" && task.ResultHandle == "") {
			return true, nil
		}
	}
	return false, readErr
}
