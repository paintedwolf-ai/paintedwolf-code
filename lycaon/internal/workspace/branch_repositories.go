package workspace

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// The preparation record names repositories the host installed. A directory
// called .git elsewhere is ordinary worker content.
func repositoryEvidence(ctx context.Context, stateRoot, root string, roots []projectroot.RootRef, manifest *checkpoint.Manifest, verify bool) (map[string]string, error) {
	record, err := readMaterializedGitRecord(root)
	if err != nil {
		return nil, err
	}
	states := make(map[string]string)
	for _, view := range record.Views {
		for _, repo := range view.Repos {
			dir, err := recordedGitDir(root, view.WorktreeDir, view.WorktreeRel, repo.RepoRel)
			var missing *MissingRepositoryError
			if errors.As(err, &missing) {
				continue
			}
			if err != nil {
				return nil, err
			}
			rel, err := filepath.Rel(root, dir)
			if err != nil {
				return nil, err
			}
			state, err := privategit.ReadRepositoryState(ctx, dir, dir, false)
			if err != nil {
				return nil, fmt.Errorf("inspect repository %s: %w", dir, err)
			}
			if verify {
				source, err := projectroot.ActiveRoot(roots, view.RootID)
				if err != nil {
					return nil, err
				}
				if err := recovery.CheckRepository(ctx, source, repo.RepoRel, state, manifest, BranchGitObjectStores(stateRoot, root)); err != nil {
					return nil, fmt.Errorf("%w: keep repository %s: %w", ErrBranchRetained, dir, err)
				}
			}
			states[filepath.ToSlash(rel)] = state.Digest()
		}
	}
	return states, nil
}

// unsavedRepositories finds the repositories of a copied folder whose state neither its latest
// checkpoint nor the project holds. One that cannot be compared counts as unsaved. It fails when it
// cannot tell which repositories the folder has or where they are.
func unsavedRepositories(ctx context.Context, stateRoot, root string, roots []projectroot.RootRef, meta JobMeta) (map[string]string, error) {
	record, err := readMaterializedGitRecord(root)
	if err != nil {
		return nil, err
	}
	var manifest *checkpoint.Manifest
	if id := meta.LastPublishedCheckpointID; id != "" {
		if _, saved, err := meta.OpenPublication(stateRoot, id); err == nil {
			manifest = &saved
		}
	}
	unsaved := make(map[string]string)
	for _, view := range record.Views {
		for _, repo := range view.Repos {
			dir, err := recordedGitDir(root, view.WorktreeDir, view.WorktreeRel, repo.RepoRel)
			if _, missing := errors.AsType[*MissingRepositoryError](err); missing {
				continue
			}
			if err != nil {
				return nil, err
			}
			state, err := privategit.ReadRepositoryState(ctx, dir, dir, false)
			if err == nil {
				var source projectroot.RootRef
				if source, err = projectroot.ActiveRoot(roots, view.RootID); err == nil {
					err = recovery.CheckRepository(ctx, source, repo.RepoRel, state, manifest, BranchGitObjectStores(stateRoot, root))
				}
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err != nil {
				unsaved[filepath.Join(view.RootID, filepath.FromSlash(repo.RepoRel), ".git")] = dir
			}
		}
	}
	return unsaved, nil
}

func (view *branchLayeredView) refsChanged(ctx context.Context, root string, evidence BranchEvidence) (bool, error) {
	mgr := view.services.privateGit
	if mgr == nil {
		return false, nil
	}
	var prior checkpoint.PrivateGitSnapshot
	if evidence.StartCheckpointID != "" {
		meta, err := ReadBranchMeta(evidence.StateRoot, root)
		if err != nil {
			return false, err
		}
		_, start, err := meta.OpenPublication(evidence.StateRoot, evidence.StartCheckpointID)
		if err != nil {
			return false, err
		}
		prior = start.PrivateGit
	}
	for _, id := range append([]string{view.viewID}, mgr.SecondaryViews(view.viewID)...) {
		head, refs := prior.HeadRef, prior.Refs
		if id != view.viewID {
			secondary := prior.Roots[strings.TrimPrefix(id, view.viewID+"-")]
			head, refs = secondary.HeadRef, secondary.Refs
		}
		var base *privategit.RepositoryState
		if head != "" || len(refs) > 0 {
			base = &privategit.RepositoryState{Head: head, Refs: refs}
		}
		if changed, err := mgr.RefsChanged(ctx, id, base); err != nil || changed {
			return changed, err
		}
	}
	return false, nil
}
