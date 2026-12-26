package workspace

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// The preparation record names repositories the host installed. A directory
// called .git elsewhere is ordinary worker content.
func repositoryEvidence(ctx context.Context, root string, roots []projectroot.RootRef, manifest *checkpoint.Manifest, verify bool) (result map[string]string, failure error) {
	defer func() {
		stage := "digest"
		if verify {
			stage = "verify"
		}
		outcome := "no-present-repository"
		switch {
		case errors.Is(failure, ErrBranchRetained):
			outcome = "different"
		case failure != nil:
			outcome = "error"
		case len(result) > 0:
			outcome = "verified"
		}
		sampleRetention(root, stage, manifest != nil, outcome)
	}()
	record, err := readMaterializedGitRecord(root)
	if err != nil {
		return nil, err
	}
	states := make(map[string]string)
	for _, view := range record.Views {
		for _, repo := range view.Repos {
			_, dir, _, err := resolveConfinedRepoGitDir(root, view.WorktreeDir, view.WorktreeRel, repo.RepoRel)
			if err != nil {
				return nil, err
			}
			rel, err := filepath.Rel(root, dir)
			if err != nil {
				return nil, err
			}
			// A restored archive may carry only the old preparation record.
			// No repository is exempt when its directory is absent.
			if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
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
				if err := accountRepository(ctx, root, source, repo.RepoRel, state, manifest); err != nil {
					return nil, fmt.Errorf("keep repository %s: %w", dir, err)
				}
			}
			states[filepath.ToSlash(rel)] = state.Digest()
		}
	}
	return states, nil
}

func accountRepository(ctx context.Context, root string, source projectroot.RootRef, rel string, state privategit.RepositoryState, m *checkpoint.Manifest) (failure error) {
	reason := "no-checkpoint"
	if m != nil {
		reason = "nested"
	}
	defer func() {
		outcome := "project"
		switch {
		case errors.Is(failure, ErrBranchRetained):
			outcome = "different"
		case failure != nil:
			outcome = "error"
		case reason == "rebuilt":
			outcome = "checkpoint"
		}
		sampleRetention(root, "repo", m != nil, reason+"/"+outcome)
	}()
	if m != nil && rel == "." {
		saved := m.PrivateGit.Roots[source.ID]
		if source.IsPrimary {
			saved = checkpoint.RootGitRefs{HeadRef: m.PrivateGit.HeadRef, Refs: m.PrivateGit.Refs}
		}
		ok, err := state.RebuildsFrom(ctx, saved.HeadRef, saved.Refs, BranchGitObjectStores(root))
		switch {
		case err != nil:
			reason = "rebuild-error"
		case ok:
			reason = "rebuilt"
		case state.Detached != "":
			reason = "detached"
		case state.Stash != "":
			reason = "stash"
		case saved.HeadRef == "" || saved.HeadRef != state.Head:
			reason = "head"
		case !maps.Equal(saved.Refs, state.Refs):
			reason = "refs"
		default:
			reason = "index-or-missing-tip"
		}
		if err != nil || ok {
			return err
		}
	}
	dir, common, err := checkpoint.ResolveGitDirs(filepath.Join(source.Path, filepath.FromSlash(rel)), source.Path)
	if err != nil {
		return err
	}
	current, err := privategit.ReadRepositoryState(ctx, dir, common, true)
	if err != nil {
		return err
	}
	if current.Digest() != state.Digest() {
		return ErrBranchRetained
	}
	return nil
}
