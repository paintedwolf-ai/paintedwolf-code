package promotionstate

import (
	"context"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/pkg/api"
)

// heldPreview is a result's latest preview, and what tells whether everything it
// read is unchanged.
type heldPreview struct {
	found     overlayplan.PreviewSnapshot
	unchanged func(context.Context) bool
}

// promotePathSessionStore holds one session's promote bookkeeping.
type promotePathSessionStore struct {
	byJob      map[string][]api.WorkerPromotePathStatus // jobID -> path status
	previewJob map[string]heldPreview                   // jobID -> latest preview
}

// RecordPromotePathStatus caches path status for board injection. When statuses
// are not of the whole result, the other paths keep theirs.
func (m *Service) RecordPromotePathStatus(sessionID, jobID string, statuses []api.WorkerPromotePathStatus, whole bool) {
	if m == nil {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	sessionID = strings.TrimSpace(sessionID)
	jobID = strings.TrimSpace(jobID)
	if sessionID == "" || jobID == "" || len(statuses) == 0 {
		return
	}
	store, ok := m.promotePathStatus.Load(sessionID)
	if !ok || store == nil {
		store = &promotePathSessionStore{
			byJob:      map[string][]api.WorkerPromotePathStatus{},
			previewJob: map[string]heldPreview{},
		}
	}
	if store.byJob == nil {
		store.byJob = map[string][]api.WorkerPromotePathStatus{}
	}
	if store.previewJob == nil {
		store.previewJob = map[string]heldPreview{}
	}
	statuses = slices.Clone(statuses)
	if !whole {
		statuses = NormalizePromotePathStatusRows(append(statuses, store.byJob[jobID]...))
	}
	store.byJob[jobID] = statuses
	m.promotePathStatus.Store(sessionID, store)
}

// RecordPreview keeps what a result's latest preview found. unchanged reports
// whether everything the preview read is as it was then.
func (m *Service) RecordPreview(sessionID, jobID string, found overlayplan.PreviewSnapshot, unchanged func(context.Context) bool) {
	if m == nil {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	sessionID = strings.TrimSpace(sessionID)
	jobID = strings.TrimSpace(jobID)
	if sessionID == "" || jobID == "" {
		return
	}
	store, ok := m.promotePathStatus.Load(sessionID)
	if !ok || store == nil {
		store = &promotePathSessionStore{byJob: map[string][]api.WorkerPromotePathStatus{}}
	}
	if store.previewJob == nil {
		store.previewJob = map[string]heldPreview{}
	}
	store.previewJob[jobID] = heldPreview{found: clonePreview(found), unchanged: unchanged}
	m.promotePathStatus.Store(sessionID, store)
}

// Preview returns a result's latest preview and whether it is current. It
// reads what the preview read and never runs one.
func (m *Service) Preview(ctx context.Context, sessionID, jobID string) (overlayplan.PreviewSnapshot, bool) {
	held, ok := m.heldPreview(strings.TrimSpace(sessionID), strings.TrimSpace(jobID))
	if !ok {
		return overlayplan.PreviewSnapshot{}, false
	}
	held.found.Current = held.unchanged(ctx)
	return held.found, true
}

func (m *Service) heldPreview(sessionID, jobID string) (heldPreview, bool) {
	if m == nil {
		return heldPreview{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	store, ok := m.promotePathStatus.Load(sessionID)
	if !ok || store == nil {
		return heldPreview{}, false
	}
	held, ok := store.previewJob[jobID]
	held.found = clonePreview(held.found)
	return held, ok
}

func clonePreview(p overlayplan.PreviewSnapshot) overlayplan.PreviewSnapshot {
	p.PromoteAfter, p.BlockedBy = slices.Clone(p.PromoteAfter), slices.Clone(p.BlockedBy)
	p.CleanPaths, p.ConflictPaths = slices.Clone(p.CleanPaths), slices.Clone(p.ConflictPaths)
	return p
}

// ClearPromotePathStatus drops cached path status when a job fully merges or aborts.
func (m *Service) ClearPromotePathStatus(sessionID, jobID string) {
	if m == nil {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	sessionID = strings.TrimSpace(sessionID)
	jobID = strings.TrimSpace(jobID)
	if sessionID == "" {
		return
	}
	store, ok := m.promotePathStatus.Load(sessionID)
	if !ok || store == nil || store.byJob == nil {
		return
	}
	if jobID == "" {
		m.promotePathStatus.Delete(sessionID)
		return
	}
	delete(store.byJob, jobID)
	if store.previewJob != nil {
		delete(store.previewJob, jobID)
	}
	if len(store.byJob) == 0 && len(store.previewJob) == 0 {
		m.promotePathStatus.Delete(sessionID)
	}
}

// PromotePathBoardLines returns cached promote path rows for pending write jobs.
func (m *Service) PromotePathBoardLines(sessionID string) []api.WorkerPromoteJobPathStatus {
	if m == nil {
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	store, ok := m.promotePathStatus.Load(sessionID)
	if !ok || store == nil || len(store.byJob) == 0 {
		return nil
	}
	ids := make([]string, 0, len(store.byJob))
	for id := range store.byJob {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]api.WorkerPromoteJobPathStatus, 0, len(ids))
	for _, id := range ids {
		paths := store.byJob[id]
		if len(paths) == 0 {
			continue
		}
		out = append(out, api.WorkerPromoteJobPathStatus{
			WorkerID: id,
			Paths:    append([]api.WorkerPromotePathStatus(nil), paths...),
		})
	}
	return out
}

// NormalizePromotePathStatusRows dedupes and normalizes path_status rows for cache storage.
func NormalizePromotePathStatusRows(statuses []api.WorkerPromotePathStatus) []api.WorkerPromotePathStatus {
	seen := map[string]struct{}{}
	var out []api.WorkerPromotePathStatus
	for _, row := range statuses {
		p := filepath.ToSlash(filepath.Clean(strings.TrimSpace(row.Path)))
		if p == "" || p == "." || sandbox.HasParentTraversal(p) {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		row.Path = p
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}
