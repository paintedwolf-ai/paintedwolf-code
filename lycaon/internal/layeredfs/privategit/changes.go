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

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// establishedRepositories lists the view's private repositories, also those that an earlier process made.
// Asking must not initialize one.
func (m *Manager) establishedRepositories(ctx context.Context, view *managedView) (map[string]initializedRepo, error) {
	rels, err := recordedRepositories(m, view.viewID)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(rels, ".") {
		rels = append(rels, ".")
	}
	established := make(map[string]initializedRepo)
	view.mu.Lock()
	defer view.mu.Unlock()
	for _, rel := range rels {
		lookup, err := establishedRepoLocked(ctx, m, view, rel)
		if err != nil {
			return nil, err
		}
		if lookup.established {
			repo := view.repos[rel]
			established[rel] = initializedRepo{privateGitDir: lookup.gitDir, initialHeadOID: repo.initialHeadOID, initialRefs: repo.initialRefs}
		}
	}
	return established, nil
}

// EstablishRepositories opens the view's private repositories for reading. Git checks those of an earlier
// process, so this comes before writes are held.
func (m *Manager) EstablishRepositories(ctx context.Context, viewID string) error {
	view := m.viewByID(viewID)
	if view == nil {
		return nil
	}
	_, err := m.establishedRepositories(ctx, view)
	return err
}

// readyRepositories gives the private repositories that are established, without starting a process.
func (view *managedView) readyRepositories() (map[string]initializedRepo, error) {
	view.mu.Lock()
	defer view.mu.Unlock()
	ready := make(map[string]initializedRepo, len(view.repos))
	for rel, repo := range view.repos {
		if repo == nil || repo.privateGitDir == "" {
			continue
		}
		if !repo.verified {
			return nil, fmt.Errorf("%w: the repository %s is not checked yet", layeredfs.ErrGitPending, rel)
		}
		ready[rel] = initializedRepo{privateGitDir: repo.privateGitDir, initialHeadOID: repo.initialHeadOID, initialRefs: repo.initialRefs}
	}
	return ready, nil
}

// RefsChanged compares the established private repositories of a view with where the round
// started: bases by repository when the round continues a checkpoint, and otherwise the tips each
// repository had when it was made.
func (m *Manager) RefsChanged(ctx context.Context, viewID string, bases map[string]RepositoryState) (bool, error) {
	view := m.viewByID(viewID)
	if view == nil {
		return false, nil
	}
	established, err := m.establishedRepositories(ctx, view)
	if err != nil || len(established) == 0 {
		return false, err
	}
	if err := syncViewGitOverlay(view); err != nil {
		return false, err
	}
	for rel, repo := range established {
		var start *RepositoryState
		if base, ok := bases[rel]; ok {
			start = &base
		}
		if changed, err := establishedRefsChanged(m, view, repo, start); err != nil || changed {
			return changed, err
		}
	}
	return false, nil
}

// CheckpointRepository is a repository whose state a checkpoint must hold.
type CheckpointRepository struct{ RootID, Rel string }

// CheckpointRepositories lists what a checkpoint of the view must hold: the root's own repository, and
// each one further down that moved since it was made. The others still are as the project has them. It starts
// no process, and needs EstablishRepositories before.
func (m *Manager) CheckpointRepositories(viewID string) ([]CheckpointRepository, error) {
	view := m.viewByID(viewID)
	if view == nil {
		return nil, nil
	}
	established, err := view.readyRepositories()
	if err != nil || len(established) == 0 {
		return nil, err
	}
	if err := syncViewGitOverlay(view); err != nil {
		return nil, err
	}
	var repositories []CheckpointRepository
	for _, rel := range slices.Sorted(maps.Keys(established)) {
		moved := rel == "."
		if !moved {
			if moved, err = establishedRefsChanged(m, view, established[rel], nil); err != nil {
				return nil, err
			}
		}
		if moved {
			repositories = append(repositories, CheckpointRepository{RootID: view.rootID, Rel: rel})
		}
	}
	return repositories, nil
}

func (m *Manager) viewByID(viewID string) *managedView {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.views[viewID]
}

// establishedRefsChanged reads only HEAD and the refs, because a checkpoint asks while it holds the view.
func establishedRefsChanged(m *Manager, view *managedView, repo initializedRepo, base *RepositoryState) (bool, error) {
	opened, err := openViewRepo(m, view, repo.privateGitDir)
	if err != nil {
		return false, err
	}
	defer opened.close()
	head, err := opened.head()
	if err != nil {
		return false, err
	}
	refs, err := opened.refs()
	if err != nil {
		return false, err
	}
	if base != nil {
		detached := ""
		if head.symbolic == "" {
			detached = head.oid
		}
		return head.symbolic != base.Head || detached != base.Detached || !maps.Equal(refs, base.Refs), nil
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
