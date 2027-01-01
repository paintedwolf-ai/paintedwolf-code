package privategit

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// RefsChanged compares the established private repositories of a view with where the round
// started: base for the root's own repository when the round continues a checkpoint, and otherwise
// the tips each repository had when it was made. Inspecting a view must not initialize a private
// repository.
func (m *Manager) RefsChanged(ctx context.Context, viewID string, base *RepositoryState) (bool, error) {
	m.mu.RLock()
	view := m.views[viewID]
	m.mu.RUnlock()
	if view == nil {
		return false, nil
	}
	rels, err := recordedRepositories(m, viewID)
	if err != nil {
		return false, err
	}
	if !slices.Contains(rels, ".") {
		rels = append(rels, ".")
	}
	established := make(map[string]initializedRepo)
	view.mu.Lock()
	for _, rel := range rels {
		lookup, err := establishedRepoLocked(ctx, m, view, rel)
		if err != nil {
			view.mu.Unlock()
			return false, err
		}
		if lookup.established {
			repo := view.repos[rel]
			established[rel] = initializedRepo{privateGitDir: lookup.gitDir, initialHeadOID: repo.initialHeadOID, initialRefs: repo.initialRefs}
		}
	}
	view.mu.Unlock()
	if len(established) == 0 {
		return false, nil
	}
	if err := syncViewGitOverlay(view); err != nil {
		return false, err
	}
	for rel, repo := range established {
		start := base
		if rel != "." {
			start = nil
		}
		if changed, err := establishedRefsChanged(ctx, m, view, repo, start); err != nil || changed {
			return changed, err
		}
	}
	return false, nil
}

// HoldsRepository reports whether the view's root has an established private repository, also one that
// an earlier process made. Asking must not initialize one.
func (m *Manager) HoldsRepository(ctx context.Context, viewID string) (bool, error) {
	m.mu.RLock()
	view := m.views[viewID]
	m.mu.RUnlock()
	if view == nil {
		return false, nil
	}
	view.mu.Lock()
	defer view.mu.Unlock()
	lookup, err := establishedRepoLocked(ctx, m, view, ".")
	return lookup.established, err
}

func establishedRefsChanged(ctx context.Context, m *Manager, view *managedView, repo initializedRepo, base *RepositoryState) (bool, error) {
	opened, err := openViewRepo(m, view, repo.privateGitDir)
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
	return tipsMoved(head.oid, refs, repo.initialHeadOID, repo.initialRefs), nil
}

// tipsMoved compares a repository with the tips it was made with.
func tipsMoved(head string, refs map[string]string, initialHead string, initialRefs map[string]string) bool {
	// Older records retained the starting HEAD but no ref map; a repository without refs has an empty one.
	return head != initialHead || (initialRefs != nil && !maps.Equal(refs, initialRefs)) ||
		(initialRefs == nil && refs["refs/stash"] != "")
}

// recordedRepositories names the repositories that a view has a durable record of.
func recordedRepositories(m *Manager, viewID string) ([]string, error) {
	dir := filepath.Dir(durableRepoStatePath(m, viewID, "."))
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	rels := make([]string, 0, len(entries))
	for _, entry := range entries {
		raw, err := readBoundedRegularFromDir(dir, entry.Name(), maxDurableRepoRecordBytes)
		if err != nil {
			return nil, err
		}
		rec, err := decodeRepoRecord(filepath.Join(dir, entry.Name()), raw)
		if err != nil {
			return nil, err
		}
		rels = append(rels, cleanSlashRel(rec.RepoRel))
	}
	return rels, nil
}

// RepositoriesMoved finds which of the mounted view's roots have a private repository that moved
// since it was made, and where each keeps them. It reads only what is on disk, so it also serves a
// view of an earlier process. Repositories that cannot be read count as moved, and the error says why.
func (m *Manager) RepositoriesMoved(ctx context.Context, viewID string) (map[string]string, error) {
	moved := make(map[string]string)
	ids, err := m.recordedRootViews(viewID)
	unread := []error{err}
	for _, id := range ids {
		m.mu.RLock()
		view := m.views[id]
		m.mu.RUnlock()
		err := syncViewGitOverlay(view)
		if err == nil {
			var repos map[string]disconnectedRepository
			repos, err = m.disconnectedRepositories(ctx, id)
			for _, repo := range repos {
				head := repo.state.Detached
				if repo.state.Head != "" {
					head = repo.state.Refs[repo.state.Head]
				}
				if tipsMoved(head, repo.state.Refs, repo.record.InitialHeadOID, repo.record.InitialRefs) {
					moved[id] = m.RepositoriesDir(id)
				}
			}
		}
		if err != nil && !holdsNothing(m.RepositoriesDir(id)) {
			moved[id] = m.RepositoriesDir(id)
			unread = append(unread, err)
		}
	}
	return moved, errors.Join(unread...)
}

// DropAbsent leaves out the views without any repository: there is nothing of them to keep.
func (m *Manager) DropAbsent(repositories map[string]string) {
	maps.DeleteFunc(repositories, func(_, dir string) bool { return holdsNothing(dir) })
}

func holdsNothing(dir string) bool {
	entries, err := os.ReadDir(dir)
	return errors.Is(err, fs.ErrNotExist) || err == nil && len(entries) == 0
}

// recordedRootViews names the views on disk of every root of a mounted view. If they cannot be
// listed, it names those that this process knows.
func (m *Manager) recordedRootViews(viewID string) ([]string, error) {
	ids := []string{viewID}
	entries, err := os.ReadDir(filepath.Join(m.cfg.BackingDir, "views"))
	if errors.Is(err, fs.ErrNotExist) {
		return ids, nil
	}
	if err != nil {
		return append(ids, m.SecondaryViews(viewID)...), fmt.Errorf("list the private repositories of view %s: %w", viewID, err)
	}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), SecondaryViewID(viewID, "")) {
			ids = append(ids, entry.Name())
		}
	}
	return ids, nil
}
