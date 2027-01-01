package workspace

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcescope"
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
				if err := recovery.CheckRepository(ctx, source, repo.RepoRel, state, privategit.MadeState(state, repo.InitialHead, repo.InitialRefs), manifest, BranchGitObjectStores(stateRoot, root)); err != nil {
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
					err = recovery.CheckRepository(ctx, source, repo.RepoRel, state, privategit.MadeState(state, repo.InitialHead, repo.InitialRefs), manifest, BranchGitObjectStores(stateRoot, root))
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

// leavesRepositoriesOut returns a test for folders whose own repositories no checkpoint holds: caches can
// hold many large clones.
func leavesRepositoriesOut() (func(rel string) bool, error) {
	generated, err := sourcescope.GeneratedDirs()
	if err != nil {
		return nil, err
	}
	return func(rel string) bool { return sandbox.OmitWorkerPath(rel) || generated(rel) }, nil
}

func (view *branchLayeredView) refsChanged(ctx context.Context, root string, evidence BranchEvidence) (bool, error) {
	mgr := view.services.privateGit
	if mgr == nil {
		return false, nil
	}
	leftOut, err := leavesRepositoriesOut()
	if err != nil {
		return false, err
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
	source := privategit.MadeSource{Copied: adapter.CapturedRepositories(view.viewID)}
	if view.core != nil {
		changes, err := view.core.EnumerateChanges(true)
		if err != nil {
			return false, err
		}
		source = heldRepositories(view.core, slices.DeleteFunc(changes, func(change layeredfs.ChangeEntry) bool {
			return !layeredfs.IsGitMetadataPath(change.Path.Rel)
		}))
	}
	source.LeftOut = leftOut
	secondaries := mgr.SecondaryViews(view.viewID)
	for _, id := range append([]string{view.viewID}, secondaries...) {
		bases, made := make(map[string]privategit.RepositoryState), make(map[string]privategit.RepositoryState)
		if id == view.viewID && (prior.HeadRef != "" || len(prior.Refs) > 0) {
			bases["."] = privategit.SavedState(prior.HeadRef, prior.Refs)
		}
		for key, saved := range prior.Roots {
			rootID, rel, err := checkpoint.SplitRepositoryKey(key)
			if err != nil {
				return false, err
			}
			owner := view.viewID
			if secondary := privategit.SecondaryViewID(view.viewID, rootID); slices.Contains(secondaries, secondary) {
				owner = secondary
			}
			if owner == id {
				if state := privategit.SavedState(saved.HeadRef, saved.Refs); saved.Made {
					made[rel] = state
				} else {
					bases[rel] = state
				}
			}
		}
		if changed, err := mgr.RefsChanged(ctx, id, bases); err != nil || changed {
			return changed, err
		}
		changed, err := mgr.MadeRepositoryChanged(ctx, id, source, func(rel string) (privategit.RepositoryState, bool) {
			state, found := made[rel]
			return state, found
		}, func(rel string, reason privategit.UnsavedReason) bool {
			return slices.ContainsFunc(prior.Unsaved, func(unsaved checkpoint.UnsavedRepository) bool {
				return unsaved.Path.Rel == rel && unsaved.Reason == string(reason)
			})
		})
		if err != nil || changed {
			return changed, err
		}
	}
	return false, nil
}
