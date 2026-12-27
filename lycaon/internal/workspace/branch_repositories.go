package workspace

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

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
