package recovery

import (
	"context"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// CheckRepository applies the same reconstruction requirements to
// repositories inside a copy and those served through a mount.
func CheckRepository(ctx context.Context, source projectroot.RootRef, rel string, state privategit.RepositoryState, m *checkpoint.Manifest, stores []string) error {
	if m != nil && rel == "." {
		saved := m.PrivateGit.Roots[source.ID]
		if source.IsPrimary {
			saved = checkpoint.RootGitRefs{HeadRef: m.PrivateGit.HeadRef, Refs: m.PrivateGit.Refs}
		}
		ok, err := state.RebuildsFrom(ctx, saved.HeadRef, saved.Refs, stores)
		if err != nil || ok {
			return err
		}
	}
	folder := filepath.Join(source.Path, filepath.FromSlash(rel))
	dir, common, linked := privategit.LinkedWorktreeGitDirs(folder)
	if !linked {
		var err error
		if dir, common, err = checkpoint.ResolveGitDirs(folder, source.Path); err != nil {
			return err
		}
	}
	current, err := privategit.ReadRepositoryState(ctx, dir, common, true)
	if err != nil {
		return err
	}
	if current.Digest() != state.Digest() {
		return ErrEvictUnsealedWorkRefused
	}
	return nil
}

// unsavedFirstRepositories finds the private repositories of a live view that changed since it was
// prepared. It serves a round without any checkpoint, which has no manifest to compare with. A
// repository that cannot be read counts as changed.
func (c *Coordinator) unsavedFirstRepositories(ctx context.Context, viewID string) (map[string]string, error) {
	git := c.cfg.GitManager
	if git == nil {
		return nil, nil
	}
	unsaved := make(map[string]string)
	for _, id := range append([]string{viewID}, git.SecondaryViews(viewID)...) {
		changed, err := git.RefsChanged(ctx, id, nil)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if changed || err != nil {
			unsaved[id] = git.RepositoriesDir(id)
		}
	}
	return unsaved, nil
}

func rootViewID(viewID string, root layeredfs.RootSpec) string {
	if root.IsPrimary {
		return viewID
	}
	return privategit.SecondaryViewID(viewID, root.ID)
}

// Only repositories that were accounted for separately may be left out
// of the path comparison. A new .git tree in the overlay is worker data.
func (c *Coordinator) accountMountedGit(ctx context.Context, viewID string, m checkpoint.Manifest, changes []layeredfs.ChangeEntry) ([]layeredfs.ChangeEntry, error) {
	git := c.cfg.GitManager
	if git == nil || viewID == "" {
		return changes, nil
	}
	stores := []string{git.Store().ObjectsDir()}
	for _, spec := range m.SelectedRoots {
		states, err := git.DisconnectedRepositories(ctx, rootViewID(viewID, spec))
		if err != nil {
			return nil, err
		}
		source := projectroot.RootRef{ID: spec.ID, Label: spec.Label, Path: spec.TrunkPath, IsPrimary: spec.IsPrimary}
		for rel, state := range states {
			if err := CheckRepository(ctx, source, rel, state, &m, stores); err != nil {
				return nil, err
			}
			files := changes[:0]
			for _, entry := range changes {
				_, _, metadata := layeredfs.MatchRepoGitMetadataRel(entry.Path.Rel, rel)
				if entry.Path.RootID != source.ID || !metadata {
					files = append(files, entry)
				}
			}
			changes = files
		}
	}
	return changes, nil
}
