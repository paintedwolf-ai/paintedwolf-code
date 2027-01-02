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
// repositories inside a copy and those served through a mount. made is the repository as the worker got it:
// one that is still so holds nothing of the worker's, wherever the project has moved since.
func CheckRepository(ctx context.Context, source projectroot.RootRef, rel string, state, made privategit.RepositoryState, m *checkpoint.Manifest, stores []string) error {
	if m != nil {
		held, found := m.PrivateGit.Roots[checkpoint.RepositoryKey(source.ID, rel)]
		if source.IsPrimary && rel == "." {
			held, found = checkpoint.RootGitRefs{
				HeadRef: m.PrivateGit.HeadRef, Refs: m.PrivateGit.Refs,
				Stashes: m.PrivateGit.Stashes, StagedIndex: m.PrivateGit.StagedIndex, StagedIndexSet: m.PrivateGit.StagedIndexSet,
			}, true
		}
		if found {
			saved := privategit.SavedStateWithExtras(held.HeadRef, held.Refs, toPrivateStashes(held.Stashes), toPrivateIndex(held.StagedIndex), held.StagedIndexSet)
			if ok, err := state.RebuildsFrom(ctx, saved, made.Refs, stores); err != nil || ok {
				return err
			}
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
	// Our stores keep the worker's objects only as long as the worker, so the project has to have them. If it
	// no longer does, its present state decides.
	if ok, err := state.RebuildsFrom(ctx, made, nil, []string{filepath.Join(common, "objects")}); err == nil && ok {
		return nil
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
		for rel, repo := range states {
			if err := CheckRepository(ctx, source, rel, repo.State, repo.Made, &m, stores); err != nil {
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

func toPrivateStashes(in []checkpoint.GitStashEntry) []privategit.StashEntry {
	if len(in) == 0 {
		return nil
	}
	out := make([]privategit.StashEntry, len(in))
	for i, s := range in {
		out[i] = privategit.StashEntry{OID: s.OID, Message: s.Message}
	}
	return out
}

func toPrivateIndex(in []checkpoint.GitIndexEntry) []privategit.IndexEntry {
	if len(in) == 0 {
		return nil
	}
	out := make([]privategit.IndexEntry, len(in))
	for i, e := range in {
		out[i] = privategit.IndexEntry{Mode: e.Mode, OID: e.OID, Stage: e.Stage, Path: e.Path}
	}
	return out
}
