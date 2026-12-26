package adapter

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
)

// checkWorkerFolder refuses roots placed side by side in a worker's folder that req does not name:
// the worker's tools ask for its Git at that folder and would find none.
func (req PrepareRequest) checkWorkerFolder() error {
	if len(req.TargetRootDirs) > 1 && strings.TrimSpace(req.BranchDir) == "" {
		return fmt.Errorf("view %q places %d roots and names no folder that holds them", req.ViewID, len(req.TargetRootDirs))
	}
	return nil
}

// BindMountedGit binds the Git of every root a mounted view serves to the worker req names. mountOf
// gives the facts of one root's mount.
func BindMountedGit(mgr *privategit.Manager, req PrepareRequest, view *PreparedView, mountOf func(rootID string) privategit.MountedViewBinding) error {
	if err := req.checkWorkerFolder(); err != nil {
		return err
	}
	var primary privategit.MountedViewBinding
	var others []privategit.MountedViewBinding
	for _, root := range view.Roots {
		binding := mountOf(root.RootID)
		binding.ViewID, binding.WorkerID, binding.RootID = view.ViewID, req.WorkerID, root.RootID
		binding.TrunkDir, binding.MountPath, binding.Core = root.SourcePath, root.WorkspacePath, view.Core
		if root.RootID == view.PrimaryRootID {
			binding.BranchDir = req.BranchDir
			primary = binding
			continue
		}
		others = append(others, binding)
	}
	return mgr.BindMountedRoots(primary, others, RepositoryFolders(req.Grants)...)
}

// CopiedGitBindings describes the Git of every root of a copied view, with the repositories its
// preparation built. Only the primary root's carries the worker's name.
func CopiedGitBindings(view *PreparedView, workerID, branchDir string) []privategit.MaterializedViewBinding {
	bindings := make([]privategit.MaterializedViewBinding, 0, len(view.Roots))
	for _, root := range view.Roots {
		binding := privategit.MaterializedViewBinding{
			ViewID: view.ViewID, WorkerID: workerID, BranchDir: branchDir, RootID: root.RootID,
			TrunkDir: root.SourcePath, WorktreeDir: root.WorkspacePath, Core: view.Core,
		}
		if root.RootID != view.PrimaryRootID {
			binding.ViewID = privategit.SecondaryViewID(view.ViewID, root.RootID)
			binding.WorkerID, binding.CoreViewID, binding.BranchDir = binding.ViewID, view.ViewID, ""
		}
		for key, seeded := range view.SeededGitRepos {
			rootID, repoRel, _ := strings.Cut(key, ":")
			if rootID != root.RootID || seeded.PrivateMetaDir == "" {
				continue
			}
			binding.Repos = append(binding.Repos, privategit.SeededRepo{
				RepoRel: repoRel, PrivateGitDir: seeded.PrivateMetaDir,
				Metrics: privategit.InitMetrics{ObjectsReused: seeded.ObjectsReused, BytesImported: seeded.BytesImported, BytesReused: seeded.BytesReused},
			})
		}
		bindings = append(bindings, binding)
	}
	return bindings
}

// BindCopiedGit hands the repositories of a copied view to mgr, for a new worker and a rebuilt one.
func BindCopiedGit(ctx context.Context, mgr *privategit.Manager, view *PreparedView, workerID, branchDir string) error {
	for _, binding := range CopiedGitBindings(view, workerID, branchDir) {
		if err := mgr.AdoptMaterializedView(ctx, binding); err != nil {
			return err
		}
	}
	return nil
}

// RequireWorkerGit refuses a view whose Git the worker would not find at its folder.
func RequireWorkerGit(mgr *privategit.Manager, view *PreparedView, workerID, branchDir string) error {
	dir := branchDir
	if dir == "" {
		dir = view.PrimaryWorkPath
	}
	_, managed, err := privategit.WorkerViewFolder(mgr, dir, workerID)
	if err != nil {
		return err
	}
	if !managed {
		return fmt.Errorf("adapter %s bound no private Git for worker %q", view.AdapterID, workerID)
	}
	return nil
}
