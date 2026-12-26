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

// ReconcileStaleSandboxes removes branch trees whose directory name current state does not
// retain, settling each one first. A blocked candidate is kept and reported; the rest proceed.
func ReconcileStaleSandboxes(
	ctx context.Context,
	branchRoot, primaryDir string,
	settle SandboxSettler,
	loadRetainedBranches func(context.Context) (map[string]struct{}, error),
) (removed int, err error) {
	stateRoot := filepath.Dir(strings.TrimSpace(branchRoot))
	listing, err := listAllSandboxEntries(stateRoot, branchRoot, primaryDir)
	defer listing.close()
	if err != nil {
		return 0, err
	}
	retainJobIDs, err := loadRetainedBranches(ctx)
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
		if _, keep := retainJobIDs[dir.jobID]; keep && !placedTreeSuperseded(stateRoot, dir.root) {
			continue
		}
		didRemove, blockedErr, fatalErr := reconcileStaleSandboxCandidate(ctx, stateRoot, primaryDir, dir, settle, loadRetainedBranches)
		if fatalErr != nil {
			return removed, errors.Join(append(blocked, fatalErr)...)
		}
		if blockedErr != nil {
			blocked = append(blocked, blockedErr)
			continue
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
	loadRetainedBranches func(context.Context) (map[string]struct{}, error),
) (removed bool, blockedErr error, fatalErr error) {
	releaseLifecycle, err := acquireBranchReconcile(ctx, dir.jobID)
	if err != nil {
		return false, nil, err
	}
	defer releaseLifecycle()
	releaseUse, err := tryExclusiveBranchUse(dir.project, dir.root)
	if errors.Is(err, ErrBranchInUse) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	releaseProvision, err := tryWorkspaceProvisionLock(dir.project, dir.jobID)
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
	eligible := func() (bool, error) {
		latest, err := loadRetainedBranches(ctx)
		if err != nil {
			return false, err
		}
		if _, keep := latest[dir.jobID]; keep && !placedTreeSuperseded(stateRoot, dir.root) {
			return false, nil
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
		_, err = dir.project.Lstat(dir.jobID + enginepaths.JobMetaDirSuffix)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	}
	if ok, err := eligible(); !ok {
		releaseFileLocks()
		return false, nil, err
	}
	metadata, err := sweepFolder(ctx, stateRoot, dir.project, dir.root, settle, eligible)
	releaseFileLocks()
	if err != nil {
		return false, err, nil
	}
	if metadata != metadataGone {
		return metadata == metadataKept, nil, nil
	}
	removeHeldLocks(dir.project, dir.jobID)
	if err := forgetPlacedBranch(ctx, stateRoot, dir.root); err != nil {
		return false, nil, err
	}
	slog.InfoContext(ctx, "removed stale worker sandbox",
		"project_dir", strings.TrimSpace(primaryDir),
		"job_id", dir.jobID,
		"path", dir.root,
	)
	return true, nil, nil
}

func sweepFolder(ctx context.Context, stateRoot string, project *os.Root, root string, settle SandboxSettler, eligible func() (bool, error)) (metadataResult, error) {
	result, err := releaseFolder(ctx, stateRoot, project, settle, &Binding{
		Root: root,
		ID:   BranchName(root),
		ReleaseReference: func(*recovery.WorkingProof) (bool, error) {
			return eligible()
		},
	})
	// A published copy stays by policy. Read failures and incomplete
	// releases still need attention from the owner of the sweep.
	if errors.Is(err, errPublishedCopy) {
		return metadataUnchanged, nil
	}
	return result, err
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
	job, err := workerplacement.OpenDirectory(project, jobID)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrBranchMounted, root, err)
	}
	defer func() { _ = job.Close() }()
	names, err := workerplacement.DirectoryNames(job)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrBranchMounted, root, err)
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

func listSandboxEntries(project *os.Root) (sandboxListing, error) {
	parent := filepath.Clean(project.Name())
	entries, err := projectDirectories(project)
	if err != nil {
		if os.IsNotExist(err) {
			return sandboxListing{}, nil
		}
		return sandboxListing{}, err
	}
	trees := make(map[string]bool)
	for _, entry := range entries {
		job, meta := strings.CutSuffix(entry.name, enginepaths.JobMetaDirSuffix)
		if job != "" {
			trees[job] = trees[job] || !meta
		}
	}
	dirs := make([]sandboxDir, 0, len(trees))
	for job, present := range trees {
		dirs = append(dirs, sandboxDir{project: project, jobID: job, root: filepath.Join(parent, job), metadataOnly: !present})
	}
	return sandboxListing{jobs: dirs}, nil
}

func sandboxDirModTime(dir sandboxDir) (time.Time, error) {
	info, err := adapter.BoundedLstatIn(dir.project, dir.jobID)
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}
