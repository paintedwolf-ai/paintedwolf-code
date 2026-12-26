package workspace

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

// ResolveDispatchWorkspaceSelection validates an explicit adapter.WorkspaceSelection against attached
// project roots, narrowing the materialized and visible roots and subroots.
func ResolveDispatchWorkspaceSelection(
	attached []projectroot.RootRef,
	selection adapter.WorkspaceSelection,
) ([]adapter.RootGrant, []projectroot.RootRef, error) {
	grants := make([]adapter.RootGrant, 0, len(attached))
	for _, r := range attached {
		grants = append(grants, adapter.RootGrant{
			RootID:     r.ID,
			Label:      r.Label,
			SourcePath: r.Path,
			IsPrimary:  r.IsPrimary,
		})
	}
	narrowedGrants, err := adapter.ValidateWorkspaceSelection(grants, selection)
	if err != nil {
		return nil, nil, err
	}
	narrowedRefs := make([]projectroot.RootRef, 0, len(narrowedGrants))
	for _, g := range narrowedGrants {
		narrowedRefs = append(narrowedRefs, projectroot.RootRef{
			ID:        g.RootID,
			Label:     g.Label,
			Path:      g.SourcePath,
			IsPrimary: g.IsPrimary,
		})
	}
	return narrowedGrants, narrowedRefs, nil
}

// ReconcileSandboxRoots removes unreferenced branches of detached roots.
// Retained job trees and topology remain available after a project root moves.
func ReconcileSandboxRoots(ctx context.Context, branchRoot string, liveProjectDirs []string, settle SandboxSettler, loadRetainedJobs func(context.Context) (map[string]struct{}, error)) (removed int, err error) {
	live := make(map[string]struct{}, len(liveProjectDirs))
	for _, dir := range liveProjectDirs {
		if strings.TrimSpace(dir) != "" {
			live[enginepaths.ProjectKey(dir)] = struct{}{}
		}
	}
	stateRoot := filepath.Dir(strings.TrimSpace(branchRoot))
	volumes, err := workerplacement.OpenVolumes(stateRoot)
	if err != nil {
		return 0, err
	}
	defer volumes.Close()
	err = visitBranchBases(volumes, branchRoot, func(base branchBase) error {
		branches, branchErr := reconcileBranchRoots(ctx, base, stateRoot, live, settle, loadRetainedJobs)
		removed += branches
		return branchErr
	})
	return removed, err
}

type detachedBranchBucket struct {
	key  string
	info os.FileInfo
	jobs map[string]struct{}
}

func detachedBranchCandidates(ctx context.Context, base branchBase, live map[string]struct{}) ([]detachedBranchBucket, error) {
	entries, err := fs.ReadDir(base.root.FS(), ".")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var candidates []detachedBranchBucket
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !entry.IsDir() || !validProjectKey(entry.Name()) {
			continue
		}
		if _, ok := live[entry.Name()]; ok {
			continue
		}
		project, err := workerplacement.OpenDirectory(base.root, entry.Name())
		if err != nil {
			return nil, err
		}
		info, statErr := project.Stat(".")
		children, err := workerplacement.DirectoryNames(project)
		_ = project.Close()
		if statErr != nil {
			return nil, statErr
		}
		if err != nil {
			return nil, err
		}
		bucket := detachedBranchBucket{key: entry.Name(), info: info, jobs: make(map[string]struct{})}
		for _, jobID := range children {
			for _, suffix := range []string{enginepaths.JobMetaDirSuffix, branchUseLockSuffix, provisionLockSuffix} {
				if strings.HasSuffix(jobID, suffix) {
					jobID = strings.TrimSuffix(jobID, suffix)
					break
				}
			}
			if validBranchName(jobID) && base.owns(entry.Name(), jobID) {
				bucket.jobs[jobID] = struct{}{}
			}
		}
		candidates = append(candidates, bucket)
	}
	return candidates, nil
}

func reconcileBranchRoots(ctx context.Context, base branchBase, stateRoot string, live map[string]struct{}, settle SandboxSettler, loadRetainedJobs func(context.Context) (map[string]struct{}, error)) (int, error) {
	if loadRetainedJobs == nil {
		return 0, nil
	}
	candidates, err := detachedBranchCandidates(ctx, base, live)
	if err != nil || len(candidates) == 0 {
		return 0, err
	}
	// Jobs exist before provisioning. Loading ownership after enumeration protects
	// a branch published during the scan; later branches are not candidates.
	retainedJobs, err := loadRetainedJobs(ctx)
	if err != nil {
		return 0, err
	}
	removed := 0
	var blocked []error
	for _, bucket := range candidates {
		changed, err := reconcileDetachedBranchBucket(ctx, stateRoot, base, bucket, settle, retainedJobs, loadRetainedJobs)
		if err != nil {
			blocked = append(blocked, err)
		}
		if changed {
			removed++
		}
	}
	return removed, errors.Join(blocked...)
}

func reconcileDetachedBranchBucket(
	ctx context.Context,
	stateRoot string,
	base branchBase,
	bucket detachedBranchBucket,
	settle SandboxSettler,
	retainedJobs map[string]struct{},
	loadRetainedJobs func(context.Context) (map[string]struct{}, error),
) (bool, error) {
	project, err := workerplacement.OpenDirectory(base.root, bucket.key)
	if err != nil {
		return false, err
	}
	defer func() { _ = project.Close() }()
	if info, err := project.Stat("."); err != nil || !os.SameFile(info, bucket.info) {
		return false, ErrBranchVolumeUnavailable
	}
	changed := false
	var blocked []error
	for jobID := range bucket.jobs {
		if err := ctx.Err(); err != nil {
			return changed, err
		}
		if _, keep := retainedJobs[jobID]; keep {
			continue
		}
		root := filepath.Join(project.Name(), jobID)
		// A placed worker owns the state-side mirror until its physical tree is removed.
		if base.id == "" && branchIsPlaced(stateRoot, root) {
			continue
		}
		removed, blockedErr, err := removeUnownedBranch(ctx, project, stateRoot, jobID, root, settle, loadRetainedJobs)
		if err != nil {
			return changed, errors.Join(append(blocked, err)...)
		}
		if blockedErr != nil {
			blocked = append(blocked, blockedErr)
			continue
		}
		changed = changed || removed
	}
	// The placement registry owns this directory and may already have
	// removed it with the last worker on the volume.
	if base.id != "" {
		return changed, errors.Join(blocked...)
	}
	entries, err := workerplacement.DirectoryNames(project)
	if err != nil {
		return changed, errors.Join(append(blocked, err)...)
	}
	if len(entries) == 0 {
		if _, err := base.root.Lstat(bucket.key); errors.Is(err, os.ErrNotExist) {
			return changed, errors.Join(blocked...)
		}
		if err := checkProject(project); err != nil {
			return changed, err
		}
		return true, base.root.Remove(bucket.key)
	}
	return changed, errors.Join(blocked...)
}

func removeUnownedBranch(
	ctx context.Context,
	project *os.Root,
	stateRoot, jobID, root string,
	settle SandboxSettler,
	loadRetainedJobs func(context.Context) (map[string]struct{}, error),
) (removed bool, blockedErr error, fatalErr error) {
	releaseLifecycle, err := acquireBranchReconcile(ctx, jobID)
	if err != nil {
		return false, nil, err
	}
	defer releaseLifecycle()
	releaseUse, err := tryExclusiveBranchUse(project, root)
	if errors.Is(err, ErrBranchInUse) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	releaseProvision, err := tryWorkspaceProvisionLock(project, jobID)
	if errors.Is(err, ErrBranchInUse) {
		releaseUse()
		return false, nil, nil
	}
	if err != nil {
		releaseUse()
		return false, nil, err
	}
	releaseFileLocks := func() {
		releaseProvision()
		releaseUse()
	}
	if err := ctx.Err(); err != nil {
		releaseFileLocks()
		return false, nil, err
	}
	latestRetained, err := loadRetainedJobs(ctx)
	if err != nil {
		releaseFileLocks()
		return false, nil, err
	}
	if _, keep := latestRetained[jobID]; keep {
		releaseFileLocks()
		return false, nil, nil
	}
	metadata, err := sweepFolder(ctx, stateRoot, project, root, settle, func() (bool, error) {
		current, err := loadRetainedJobs(ctx)
		_, keep := current[jobID]
		return !keep && err == nil, err
	})
	releaseFileLocks()
	if err != nil {
		return false, err, nil
	}
	if metadata != metadataGone {
		return metadata == metadataKept, nil, nil
	}
	removeHeldLocks(project, jobID)
	if err := forgetPlacedBranch(ctx, stateRoot, root); err != nil {
		return false, nil, err
	}
	return true, nil, nil
}
