package privategit

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

type disconnectedRepository struct {
	record durableRepoRecord
	state  RepositoryState
}

// DisconnectedRepositories reads the state of every private repository of a view from disk.
func (m *Manager) DisconnectedRepositories(ctx context.Context, viewID string) (map[string]RepositoryState, error) {
	repos, err := m.disconnectedRepositories(ctx, viewID)
	if err != nil {
		return nil, err
	}
	states := make(map[string]RepositoryState, len(repos))
	for rel, repo := range repos {
		states[rel] = repo.state
	}
	return states, nil
}

// disconnectedRepositories reads both sides of the durable binding. A
// repository without a record cannot be treated as an unused mount.
func (m *Manager) disconnectedRepositories(ctx context.Context, viewID string) (map[string]disconnectedRepository, error) {
	if viewID == "." || !filepath.IsLocal(viewID) || filepath.Base(viewID) != viewID {
		return nil, ErrInvalidRepoStateRecord
	}
	root, err := os.OpenRoot(m.cfg.BackingDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	view := filepath.Join("views", viewID)
	records := filepath.Join(view, "repo-state")
	repos := filepath.Join(view, "private-git")
	names, err := viewEntries(root, records)
	if err != nil {
		return nil, err
	}
	dirs, err := viewEntries(root, repos)
	if err != nil {
		return nil, err
	}
	states := make(map[string]disconnectedRepository)
	for _, name := range names {
		path := filepath.Join(records, name.Name())
		raw, _, err := readBoundedRegularFromRoot(root, path, maxDurableRepoRecordBytes)
		if err != nil {
			return nil, err
		}
		rec, err := decodeRepoRecord(path, raw)
		if err != nil {
			return nil, err
		}
		rel := rec.RepoRel
		if !filepath.IsLocal(rel) || cleanSlashRel(rel) != rel || filepath.Base(durableRepoStatePath(m, viewID, rel)) != name.Name() {
			return nil, ErrInvalidRepoStateRecord
		}
		if err := validateDurableRepoRecord(m, nil, viewID, rel, rec); err != nil {
			return nil, err
		}
		if rec.Status == repoStatusNoSourceRepo {
			continue
		}
		if rec.Status != repoStatusEstablished {
			return nil, ErrInvalidRepoStateRecord
		}
		dir := filepath.Join(repos, sanitizeRepoKey(rel), ".git")
		if err := requireViewDirectory(root, dir); err != nil {
			return nil, err
		}
		git := filepath.Join(root.Name(), dir)
		state, err := ReadRepositoryState(ctx, git, git, false)
		if err != nil {
			return nil, fmt.Errorf("inspect mounted repository %s: %w", rel, err)
		}
		states[rel] = disconnectedRepository{record: rec, state: state}
	}
	if len(states) != len(dirs) {
		return nil, fmt.Errorf("%w: unmatched private repositories for %s", ErrInvalidRepoStateRecord, viewID)
	}
	return states, nil
}

func viewEntries(root *os.Root, path string) ([]fs.DirEntry, error) {
	if err := requireViewDirectory(root, path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return fs.ReadDir(root.FS(), path)
}

func requireViewDirectory(root *os.Root, path string) error {
	if path == "." {
		return nil
	}
	if err := requireViewDirectory(root, filepath.Dir(path)); err != nil {
		return err
	}
	info, err := root.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return ErrUnauthorizedGitTarget
	}
	return nil
}
