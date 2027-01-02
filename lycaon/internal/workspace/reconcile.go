package workspace

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

// SandboxSettler proves nothing recorded can still reach a worker's data. An error
// keeps the sandbox, and the settler retains the state a later retry resumes from.
type SandboxSettler func(context.Context, *Binding) (FolderRelease, error)

// ReleasedFolders returns which of the named worker folders are free to remove.
// A folder it does not know may belong to a newer copy of the store.
type ReleasedFolders func(ctx context.Context, names []string) (map[string]struct{}, error)

func (released ReleasedFolders) has(ctx context.Context, name string) (bool, error) {
	free, err := released(ctx, []string{name})
	_, ok := free[name]
	return ok && err == nil, err
}

// ReconcileStaleSandboxes removes the worker folders of a project that are released, settling
// each one first. A blocked candidate is kept and reported; the rest proceed.
func ReconcileStaleSandboxes(
	ctx context.Context,
	branchRoot, primaryDir string,
	settle SandboxSettler,
	released ReleasedFolders,
) (removed int, err error) {
	stateRoot := filepath.Dir(strings.TrimSpace(branchRoot))
	listing, err := listAllSandboxEntries(stateRoot, branchRoot, primaryDir)
	defer listing.close()
	if err != nil {
		return 0, err
	}
	names := make([]string, 0, len(listing.jobs))
	for _, dir := range listing.jobs {
		names = append(names, dir.jobID)
	}
	free, err := released(ctx, names)
	if err != nil {
		return 0, err
	}
	sort.Slice(listing.jobs, func(i, j int) bool {
		modI, errI := sandboxDirModTime(listing.jobs[i])
		modJ, errJ := sandboxDirModTime(listing.jobs[j])
		if errI != nil {
			return false
		}
		if errJ != nil {
			return true
		}
		return modI.Before(modJ)
	})
	var blocked []error
	for _, dir := range listing.jobs {
		if err := ctx.Err(); err != nil {
			return removed, errors.Join(append(blocked, err)...)
		}
		if _, ok := free[dir.jobID]; !ok {
			continue
		}
		didRemove, blockedErr, fatalErr := reconcileStaleSandboxCandidate(ctx, stateRoot, primaryDir, dir, settle, released)
		if fatalErr != nil {
			return removed, errors.Join(append(blocked, fatalErr)...)
		}
		if blockedErr != nil {
			blocked = append(blocked, blockedErr)
		}
		if didRemove {
			removed++
		}
	}
	return removed, errors.Join(blocked...)
}

func reconcileStaleSandboxCandidate(
	ctx context.Context,
	stateRoot, primaryDir string,
	dir sandboxDir,
	settle SandboxSettler,
	released ReleasedFolders,
) (removed bool, blockedErr error, fatalErr error) {
	releaseLifecycle, err := acquireBranchReconcile(ctx, dir.jobID)
	if err != nil {
		return false, nil, err
	}
	defer releaseLifecycle()
	locks, err := tryBranchRemoval(dir.project, dir.root)
	if errors.Is(err, ErrBranchInUse) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	defer locks.close()
	eligible := func() (bool, error) {
		if free, err := released.has(ctx, dir.jobID); !free {
			return false, err
		}
		info, err := adapter.BoundedLstatIn(dir.project, dir.jobID)
		if err == nil {
			if !info.IsDir() {
				return false, fmt.Errorf("expected worker directory: %s", dir.root)
			}
			return !dir.metadataOnly, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		if enginepaths.WorkerPlacementFolderOf(dir.root) == "" && branchIsPlaced(stateRoot, dir.root) {
			return false, nil
		}
		// A lock or registration may be the last evidence of a release.
		_, err = dir.project.Lstat(dir.jobID + enginepaths.JobMetaDirSuffix)
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		return err == nil, err
	}
	if ok, err := eligible(); !ok {
		return false, nil, err
	}
	metadata, err := sweepFolder(ctx, stateRoot, locks, dir.root, settle, eligible)
	if errors.Is(err, ErrBranchInUse) {
		return false, nil, nil
	}
	if err != nil {
		return metadata == metadataGone, err, nil
	}
	if metadata != metadataGone {
		return metadata == metadataKept, nil, nil
	}
	slog.InfoContext(ctx, "removed stale worker sandbox",
		"project_dir", strings.TrimSpace(primaryDir),
		"job_id", dir.jobID,
		"path", dir.root,
	)
	return true, nil, nil
}

func sweepFolder(ctx context.Context, stateRoot string, locks *exclusiveBranch, root string, settle SandboxSettler, eligible func() (bool, error)) (metadata metadataResult, resultErr error) {
	var losses releaseLosses
	defer losses.finish(&resultErr)
	result, err := releaseFolder(ctx, stateRoot, locks.project, settle, &Binding{
		Root: root,
		ID:   BranchName(root),
		ReleaseReference: func(HeldFolder, *recovery.WorkingProof) (bool, error) {
			return eligible()
		},
	}, &losses)
	// A published copy stays by policy. Read failures and incomplete
	// releases still need attention from the caller of the sweep.
	if errors.Is(err, errPublishedCopy) {
		return metadataUnchanged, nil
	}
	if err != nil || result != metadataGone {
		return result, err
	}
	if err := locks.removeHeldLocks(); err != nil {
		return metadataUnchanged, err
	}
	if err := forgetPlacedBranch(ctx, stateRoot, root); err != nil {
		if errors.Is(err, ErrBranchInUse) || errors.Is(err, ErrBranchVolumeUnavailable) {
			return metadataUnchanged, nil
		}
		return metadataUnchanged, err
	}
	return metadataGone, nil
}

// ErrBranchMounted refuses to delete through a filesystem still mounted in a branch tree.
var ErrBranchMounted = errors.New("worker branch tree is mounted")

// RefuseMountedBranch fails while a mount boundary remains at a branch root or at a per-root
// directory beneath it. It reads kernel facts, so it holds even when records are missing:
// recursive removal through a live mount would delete the worker's result.
func RefuseMountedBranch(root string) error {
	project, err := os.OpenRoot(fspath.DirectoryRootPath(filepath.Dir(root)))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = project.Close() }()
	return refuseMountedProject(project, filepath.Base(root))
}

var errBranchDirUnreadable = errors.New("branch directory unreadable")

func refuseMountedProject(project *os.Root, jobID string) error {
	if err := checkProject(project); err != nil {
		return err
	}
	root := filepath.Join(project.Name(), jobID)
	mounted, err := adapter.MountBoundaryPresent(root)
	if err != nil {
		return err
	}
	if mounted {
		return fmt.Errorf("%w: %s", ErrBranchMounted, root)
	}
	job, err := fspath.OpenDirectory(project, jobID, nil)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %w: %s: %w", ErrBranchMounted, errBranchDirUnreadable, root, err)
	}
	defer func() { _ = job.Close() }()
	names, err := workerplacement.DirectoryNames(job)
	if err != nil {
		return fmt.Errorf("%w: %w: %s: %w", ErrBranchMounted, errBranchDirUnreadable, root, err)
	}
	for _, name := range names {
		child := filepath.Join(root, name)
		mounted, err := adapter.MountBoundaryPresent(child)
		if err != nil {
			return err
		}
		if mounted {
			return fmt.Errorf("%w: %s", ErrBranchMounted, child)
		}
	}
	return checkProject(project)
}

type sandboxDir struct {
	project      *os.Root
	jobID        string
	root         string
	metadataOnly bool
}

type sandboxListing struct {
	projects []*os.Root
	jobs     []sandboxDir
}

func (listing sandboxListing) close() {
	for _, project := range listing.projects {
		_ = project.Close()
	}
}

// Both sweeps start with the same inventory. A stop can leave just
// one lock, or only the registration on a reachable placement disk.
// The value records whether the tree itself was seen at enumeration.
func (base branchBase) sweepCandidates(project *os.Root, key string, registered []string) (map[string]bool, error) {
	names, err := workerplacement.DirectoryNames(project)
	if err != nil {
		return nil, err
	}
	trees := make(map[string]bool)
	for _, job := range registered {
		if validBranchName(job) {
			trees[job] = false
		}
	}
	for _, name := range names {
		job := name
		for _, suffix := range []string{enginepaths.JobMetaDirSuffix, branchUseLockSuffix, provisionLockSuffix} {
			if strings.HasSuffix(name, suffix) {
				job = strings.TrimSuffix(name, suffix)
				break
			}
		}
		if validBranchName(job) && base.owns(key, job) {
			trees[job] = trees[job] || job == name
		}
	}
	return trees, nil
}

func (base branchBase) registeredJobs() map[string][]string {
	jobs := make(map[string][]string)
	for address, owner := range base.owners {
		if owner == base.id {
			if key, job, ok := strings.Cut(address, "/"); ok {
				jobs[key] = append(jobs[key], job)
			}
		}
	}
	return jobs
}

func sandboxDirModTime(dir sandboxDir) (time.Time, error) {
	info, err := adapter.BoundedLstatIn(dir.project, dir.jobID)
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}
