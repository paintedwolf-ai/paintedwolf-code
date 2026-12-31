package privategit

import (
	"context"
	"maps"
)

// RefsChanged compares an established private repository with the round's
// checkpoint, or its initial tips for the first round. Inspecting a view
// must not initialize a private repository.
func (m *Manager) RefsChanged(ctx context.Context, viewID string, base *RepositoryState) (bool, error) {
	m.mu.RLock()
	view := m.views[viewID]
	m.mu.RUnlock()
	if view == nil {
		return false, nil
	}
	view.mu.Lock()
	lookup, err := establishedRepoLocked(ctx, m, view, ".")
	repo := view.repos["."]
	view.mu.Unlock()
	if err != nil || !lookup.established {
		return false, err
	}
	if err := syncViewGitOverlay(view); err != nil {
		return false, err
	}
	opened, err := openViewRepo(m, view, lookup.gitDir)
	if err != nil {
		return false, err
	}
	defer opened.close()
	head, err := opened.head()
	if err != nil {
		return false, err
	}
	_, refs, err := opened.tips(ctx, m.store.ObjectsDir())
	if err != nil {
		return false, err
	}
	if base != nil {
		return head.symbolic != base.Head || !maps.Equal(refs, base.Refs), nil
	}
	// Older records retained the starting HEAD but no ref map.
	return head.oid != repo.initialHeadOID || (repo.initialRefs != nil && !maps.Equal(refs, repo.initialRefs)) ||
		(repo.initialRefs == nil && refs["refs/stash"] != ""), nil
}
