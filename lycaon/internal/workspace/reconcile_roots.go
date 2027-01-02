package workspace

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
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

// ReconcileSandboxRoots removes the released worker folders of detached roots.
// Other folders and topology remain available after a project root moves.
func ReconcileSandboxRoots(ctx context.Context, branchRoot string, liveProjectDirs []string, settle SandboxSettler, released ReleasedFolders) (removed int, err error) {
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
		branches, branchErr := reconcileBranchRoots(ctx, base, stateRoot, live, settle, released)
		removed += branches
		return branchErr
	})
	return removed, err
}

type detachedBranchBucket struct {
	key  string
	info os.FileInfo
	jobs map[string]bool
}

func detachedBranchCandidates(ctx context.Context, base branchBase, live map[string]struct{}) ([]detachedBranchBucket, error) {
	entries, err := fs.ReadDir(base.root.FS(), ".")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	registered := base.registeredJobs()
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
		project, err := fspath.OpenDirectory(base.root, entry.Name(), nil)
		if err != nil {
			return nil, err
		}
		info, statErr := project.Stat(".")
		jobs, err := base.sweepCandidates(project, entry.Name(), registered[entry.Name()])
		_ = project.Close()
		if statErr != nil {
			return nil, statErr
		}
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, detachedBranchBucket{key: entry.Name(), info: info, jobs: jobs})
	}
	return candidates, nil
}

func reconcileBranchRoots(ctx context.Context, base branchBase, stateRoot string, live map[string]struct{}, settle SandboxSettler, released ReleasedFolders) (int, error) {
	if released == nil {
		return 0, nil
	}
	candidates, err := detachedBranchCandidates(ctx, base, live)
	if err != nil || len(candidates) == 0 {
		return 0, err
	}
	// Jobs exist before provisioning. Reading what is released after enumeration
	// protects a branch published during the scan; later branches are not candidates.
	var names []string
	for _, bucket := range candidates {
		names = slices.AppendSeq(names, maps.Keys(bucket.jobs))
	}
	free, err := released(ctx, names)
	if err != nil {
		return 0, err
	}
	removed := 0
	var blocked []error
	for _, bucket := range candidates {
		changed, err := reconcileDetachedBranchBucket(ctx, stateRoot, base, bucket, settle, free, released)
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
	free map[string]struct{},
	released ReleasedFolders,
) (bool, error) {
	project, err := fspath.OpenDirectory(base.root, bucket.key, nil)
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
		if _, ok := free[jobID]; !ok {
			continue
		}
		root := filepath.Join(project.Name(), jobID)
		// A placed worker owns the state-side mirror until its physical tree is removed.
		if base.id == "" && branchIsPlaced(stateRoot, root) {
			continue
		}
		removed, blockedErr, err := removeUnownedBranch(ctx, project, stateRoot, jobID, root, settle, released)
		if err != nil {
			return changed, errors.Join(append(blocked, err)...)
		}
		if blockedErr != nil {
			blocked = append(blocked, blockedErr)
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
		return true, errors.Join(append(blocked, base.root.Remove(bucket.key))...)
	}
	return changed, errors.Join(blocked...)
}

func removeUnownedBranch(
	ctx context.Context,
	project *os.Root,
	stateRoot, jobID, root string,
	settle SandboxSettler,
	released ReleasedFolders,
) (removed bool, blockedErr error, fatalErr error) {
	releaseLifecycle, err := acquireBranchReconcile(ctx, jobID)
	if err != nil {
		return false, nil, err
	}
	defer releaseLifecycle()
	locks, err := tryBranchRemoval(project, root)
	if errors.Is(err, ErrBranchInUse) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	defer locks.close()
	if err := ctx.Err(); err != nil {
		return false, nil, err
	}
	if free, err := released.has(ctx, jobID); !free {
		return false, nil, err
	}
	metadata, err := sweepFolder(ctx, stateRoot, locks, root, settle, func() (bool, error) {
		return released.has(ctx, jobID)
	})
	if errors.Is(err, ErrBranchInUse) {
		return false, nil, nil
	}
	if err != nil {
		return metadata == metadataGone, err, nil
	}
	if metadata != metadataGone {
		return metadata == metadataKept, nil, nil
	}
	return true, nil, nil
}

// FolderNames names every worker folder that is left, with those of disks that
// are away.
func FolderNames(ctx context.Context, branchRoot string) (map[string]struct{}, error) {
	volumes, err := workerplacement.OpenVolumes(filepath.Dir(strings.TrimSpace(branchRoot)))
	if err != nil {
		return nil, err
	}
	defer volumes.Close()
	names := make(map[string]struct{})
	for address := range volumes.Branches {
		if _, job, ok := strings.Cut(address, "/"); ok {
			names[job] = struct{}{}
		}
	}
	err = visitBranchBases(volumes, branchRoot, func(base branchBase) error {
		buckets, err := detachedBranchCandidates(ctx, base, nil)
		for _, bucket := range buckets {
			for job := range bucket.jobs {
				names[job] = struct{}{}
			}
		}
		return err
	})
	return names, err
}
