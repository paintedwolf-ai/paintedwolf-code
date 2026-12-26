package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

func readMaterializedGitRecord(branchRoot string) (materializedGitRecord, error) {
	recordPath := materializedGitRecordPath(branchRoot)
	if info, err := os.Lstat(recordPath); errors.Is(err, os.ErrNotExist) {
		return materializedGitRecord{}, nil
	} else if err != nil {
		return materializedGitRecord{}, err
	} else if info.Mode()&os.ModeSymlink != 0 {
		return materializedGitRecord{}, fmt.Errorf("%w: materialized Git record is a symlink: %s", recovery.ErrIncompleteCheckpoint, recordPath)
	}
	raw, err := os.ReadFile(recordPath)
	if err != nil {
		return materializedGitRecord{}, err
	}
	var record materializedGitRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return materializedGitRecord{}, fmt.Errorf("%w: decode materialized Git record: %w", recovery.ErrIncompleteCheckpoint, err)
	}
	if record.Format != materializedGitFormat {
		return materializedGitRecord{}, fmt.Errorf("%w: unsupported materialized Git record format %d", recovery.ErrIncompleteCheckpoint, record.Format)
	}
	return record, nil
}

func readoptMaterializedRepos(ctx context.Context, services *layeredServices, branchRoot string, core *layeredfs.Core) error {
	record, err := readMaterializedGitRecord(branchRoot)
	if err != nil {
		return err
	}
	granted := make([]string, 0, len(record.Views))
	for _, gitView := range record.Views {
		granted = append(granted, gitView.TrunkDir)
	}
	for _, gitView := range record.Views {
		resolvedWT, err := confinedWorktree(branchRoot, gitView.WorktreeDir, gitView.WorktreeRel)
		if err != nil {
			return err
		}
		gitView.WorktreeDir = resolvedWT
		if gitView.BranchDir != "" {
			gitView.BranchDir = branchRoot
		}
		if err := reattachMaterializedRepos(ctx, services, branchRoot, &gitView, granted); err != nil {
			return err
		}
		if err := services.privateGit.AdoptMaterializedView(ctx, privategit.MaterializedViewBinding{
			ViewID: gitView.ViewID, WorkerID: gitView.WorkerID, RootID: gitView.RootID, CoreViewID: gitView.CoreViewID,
			BranchDir: gitView.BranchDir, TrunkDir: gitView.TrunkDir, WorktreeDir: gitView.WorktreeDir,
			Core: core, Installed: gitView.Repos,
		}); err != nil {
			return fmt.Errorf("%w: %w", recovery.ErrIncompleteCheckpoint, err)
		}
	}
	return nil
}

func isLocalOrDotRel(rel string) bool {
	return !strings.Contains(rel, "\\") && (rel == "." || filepath.IsLocal(filepath.FromSlash(rel)))
}

// confinedWorktree is where a recorded worktree lies below branchRoot, with no link on the way.
func confinedWorktree(branchRoot, worktreeDir, worktreeRel string) (string, error) {
	branchRoot = filepath.Clean(branchRoot)
	if worktreeRel != "" {
		if !isLocalOrDotRel(worktreeRel) {
			return "", fmt.Errorf("%w: invalid materialized worktree_rel %q", recovery.ErrIncompleteCheckpoint, worktreeRel)
		}
		worktreeDir = filepath.Join(branchRoot, filepath.FromSlash(worktreeRel))
	}
	rel, err := filepath.Rel(branchRoot, filepath.Clean(worktreeDir))
	if err != nil || strings.TrimSpace(worktreeDir) == "" || !isLocalOrDotRel(filepath.ToSlash(rel)) {
		return "", fmt.Errorf("%w: materialized worktree %q escapes branch root %s", recovery.ErrIncompleteCheckpoint, worktreeDir, branchRoot)
	}
	folder := branchRoot
	for name := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		folder = filepath.Join(folder, name)
		if info, err := os.Lstat(folder); err != nil || !info.IsDir() {
			return "", errors.Join(fmt.Errorf("%w: %s is not a folder of the worker", recovery.ErrIncompleteCheckpoint, folder), err)
		}
	}
	return folder, nil
}

func recordedGitDir(root, path, rel, repo string) (string, error) {
	worktree, err := confinedWorktree(root, path, rel)
	if err != nil {
		return "", err
	}
	if repo != "" && repo != "." {
		worktree, err = confinedWorktree(worktree, "", repo)
		if err != nil {
			return "", err
		}
	}
	dir := filepath.Join(worktree, ".git")
	return dir, checkMaterializedGitDir(root, dir)
}

// reattachMaterializedRepos keeps what each installed repository names before the view is adopted.
// granted are the project's folders.
func reattachMaterializedRepos(ctx context.Context, services *layeredServices, branchRoot string, gitView *materializedGitView, granted []string) error {
	if services == nil || services.privateGit == nil || services.privateGit.Store() == nil {
		return fmt.Errorf("%w: private Git store is unavailable", recovery.ErrIncompleteCheckpoint)
	}
	recorded := gitView.Repos
	gitView.Repos = nil
	for _, at := range recorded {
		repoRel := at.RepoRel
		if repoRel == "" {
			repoRel = "."
		}
		gitDir, err := recordedGitDir(branchRoot, gitView.WorktreeDir, gitView.WorktreeRel, repoRel)
		if err != nil {
			var missing *MissingRepositoryError
			if errors.As(err, &missing) {
				continue
			}
			return err
		}
		gitView.Repos = append(gitView.Repos, at)
		// The repository's own alternates name no source: a worker could have written them.
		sources := []string{adapter.RetainedGitObjectsDir(workerRuntimeDir(enginepaths.WorkerBranchesRootUnder(services.stateRoot), branchRoot))}
		// The project may have moved on since the copy. What it no longer gives matters only if an
		// object is missing.
		fromProject, projectErr := services.privateGit.SourceObjectDirs(gitView.ViewID, gitView.TrunkDir, repoRel, granted)
		sources = append(sources, fromProject...)
		if err := services.privateGit.ReattachInstalledRepo(ctx, branchRoot, gitDir, at, sources...); err != nil {
			return fmt.Errorf("%w: materialized repository %s of view %s: %w", recovery.ErrIncompleteCheckpoint, repoRel, gitView.ViewID, errors.Join(err, projectErr))
		}
	}
	return nil
}
