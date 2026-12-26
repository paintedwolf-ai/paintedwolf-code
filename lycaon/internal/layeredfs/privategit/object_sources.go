package privategit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
)

// ObjectSources binds discovered directories to the identities checked during discovery.
type ObjectSources []authorizedObjectDir

// Paths supplies the adapter's size survey. Imports require the identities as well.
func (dirs ObjectSources) Paths() []string {
	paths := make([]string, len(dirs))
	for i, dir := range dirs {
		paths[i] = dir.path
	}
	return paths
}

// A private repository borrows only from its manager. The seed store is a
// temporary input to adoption, never a location supplied by the repository.
func (s *RetainedObjectStore) privateSources(gitDir, seed string) (ObjectSources, error) {
	if info, err := os.Lstat(gitDir); err != nil {
		return nil, err
	} else if !info.IsDir() {
		return nil, ErrUnauthorizedGitTarget
	}
	root, err := os.OpenRoot(gitDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	info, exists, err := statVerifiedSubdirInRoot(root, "objects")
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrCorruptObjectStore
	}
	dirs := ObjectSources{{path: filepath.Join(gitDir, "objects"), info: info}}
	if seed != "" && seed != s.ObjectsDir() {
		info, ok, err := statVerifiedObjectDir(seed)
		if err != nil {
			return nil, err
		}
		if ok {
			dirs = append(dirs, authorizedObjectDir{path: seed, info: info})
		}
	}
	want := s.ObjectsDir() + "\n"
	match, err := hasStoreBinding(root, want)
	if err != nil {
		return nil, err
	}
	if !match {
		if _, err := fseffect.Replace(fseffect.ReplaceRequest{
			Location: fseffect.Location{Root: gitDir, Rel: "objects/info/alternates"},
			Source:   strings.NewReader(want),
			Mode:     0o644,
			DirMode:  0o700,
		}); err != nil {
			return nil, err
		}
	}
	return dirs, nil
}

// RestoreRepositoryObjects includes the original project only while reopening
// a materialized repository. A removed project need not prevent offline recovery.
func (m *Manager) RestoreRepositoryObjects(ctx context.Context, gitDir, seed, trunk, rel string, tips []string) error {
	dirs, err := m.store.privateSources(gitDir, seed)
	if err != nil {
		return err
	}
	if len(tips) == 0 {
		return nil
	}
	if trunk != "" {
		layout, err := resolveSourceRepoLayout(trunk, rel, nil, forbiddenTargetDirs(m, ""))
		if err != nil && !errors.Is(err, ErrNoSourceRepository) {
			return err
		}
		dirs = append(dirs, layout.authorizedObjects...)
	}
	_, _, err = m.store.ImportRepositoryObjects(ctx, dirs, tips)
	return err
}
