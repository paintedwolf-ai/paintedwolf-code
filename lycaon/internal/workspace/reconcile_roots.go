package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/projectroot"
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
func ReconcileSandboxRoots(ctx context.Context, branchRoot string, liveProjectDirs []string, settle SandboxSettler, loadRetainedBranches func(context.Context) (map[enginepaths.BranchName]struct{}, error)) (removed int, err error) {
	live := make(map[string]struct{}, len(liveProjectDirs))
	for _, dir := range liveProjectDirs {
		if strings.TrimSpace(dir) != "" {
			live[enginepaths.ProjectKey(dir)] = struct{}{}
		}
	}
	stateRoot := filepath.Dir(strings.TrimSpace(branchRoot))
	var errs []error
	for _, base := range branchBases(stateRoot, branchRoot) {
		branches, branchErr := reconcileBranchRoots(ctx, base, stateRoot, live, settle, loadRetainedBranches)
		removed += branches
		if branchErr != nil {
			errs = append(errs, branchErr)
		}
	}
	return removed, errors.Join(errs...)
}

type detachedBranchBucket struct {
	path string
	jobs map[string]struct{}
}

func detachedBranchCandidates(ctx context.Context, branchRoot string, live map[string]struct{}) ([]detachedBranchBucket, error) {
	if strings.TrimSpace(branchRoot) == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(branchRoot)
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
		path := filepath.Join(branchRoot, entry.Name())
		children, err := os.ReadDir(path)
		if err != nil {
			return nil, err
		}
		bucket := detachedBranchBucket{path: path, jobs: make(map[string]struct{})}
		for _, child := range children {
			name := child.Name()
			for _, suffix := range []string{enginepaths.JobMetaDirSuffix, branchUseLockSuffix, provisionLockSuffix} {
				if strings.HasSuffix(name, suffix) {
					name = strings.TrimSuffix(name, suffix)
					break
				}
			}
			if name != "" {
				bucket.jobs[name] = struct{}{}
			}
		}
		candidates = append(candidates, bucket)
	}
	return candidates, nil
}

func reconcileBranchRoots(ctx context.Context, branchRoot, stateRoot string, live map[string]struct{}, settle SandboxSettler, loadRetainedBranches func(context.Context) (map[enginepaths.BranchName]struct{}, error)) (int, error) {
	if loadRetainedBranches == nil {
		return 0, nil
	}
	candidates, err := detachedBranchCandidates(ctx, branchRoot, live)
	if err != nil || len(candidates) == 0 {
		return 0, err
	}
	// Jobs exist before provisioning. Loading ownership after enumeration protects
	// a branch published during the scan; later branches are not candidates.
	retained, err := loadRetainedBranches(ctx)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, bucket := range candidates {
		changed, err := reconcileDetachedBranchBucket(ctx, stateRoot, bucket, settle, retained, loadRetainedBranches)
		if err != nil {
			return removed, err
		}
		if changed {
			removed++
		}
	}
	return removed, nil
}

func reconcileDetachedBranchBucket(
	ctx context.Context,
	stateRoot string,
	bucket detachedBranchBucket,
	settle SandboxSettler,
	retained map[enginepaths.BranchName]struct{},
	loadRetainedBranches func(context.Context) (map[enginepaths.BranchName]struct{}, error),
) (bool, error) {
	changed := false
	var blocked []error
	for name := range bucket.jobs {
		if err := ctx.Err(); err != nil {
			return changed, err
		}
		if _, keep := retained[enginepaths.BranchName(name)]; keep {
			continue
		}
		root := filepath.Join(bucket.path, name)
		if placedBranchAbsent(stateRoot, root) {
			continue
		}
		removed, blockedErr, err := removeUnownedBranch(ctx, stateRoot, root, settle, loadRetainedBranches)
		if err != nil {
			return changed, errors.Join(append(blocked, err)...)
		}
		if blockedErr != nil {
			blocked = append(blocked, blockedErr)
			continue
		}
		changed = changed || removed
	}
	entries, err := os.ReadDir(bucket.path)
	if err != nil {
		return changed, errors.Join(append(blocked, err)...)
	}
	if len(entries) == 0 {
		return true, os.Remove(bucket.path)
	}
	return changed, errors.Join(blocked...)
}

func removeUnownedBranch(
	ctx context.Context,
	stateRoot, root string,
	settle SandboxSettler,
	loadRetainedBranches func(context.Context) (map[enginepaths.BranchName]struct{}, error),
) (removed bool, blockedErr error, fatalErr error) {
	releaseLifecycle, err := acquireBranchReconcile(ctx, enginepaths.BranchNameOf(root))
	if err != nil {
		return false, nil, err
	}
	defer releaseLifecycle()
	releaseUse, err := tryExclusiveBranchUse(root)
	if errors.Is(err, ErrBranchInUse) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	releaseProvision, err := tryWorkspaceProvisionLock(root)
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
	latestRetained, err := loadRetainedBranches(ctx)
	if err != nil {
		releaseFileLocks()
		return false, nil, err
	}
	if _, keep := latestRetained[enginepaths.BranchNameOf(root)]; keep {
		releaseFileLocks()
		return false, nil, nil
	}
	if err := settleBeforeRemoval(ctx, settle, root); err != nil {
		releaseFileLocks()
		return false, err, nil
	}
	if err := removeJobSandboxTreeAndMeta(ctx, root); err != nil {
		releaseFileLocks()
		return false, nil, err
	}
	releaseFileLocks()
	removeBranchLocks(root)
	if err := forgetPlacedBranch(ctx, stateRoot, root); err != nil {
		return false, nil, err
	}
	return true, nil, nil
}
