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
	"github.com/lycaon/lycaon/internal/workerplacement"
)

// SandboxSettler proves nothing recorded can still reach a worker's data. An error
// keeps the sandbox, and the settler retains the state a later retry resumes from.
type SandboxSettler func(ctx context.Context, jobID, root string) error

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
	orphans, err := removeUnretainedOrphanMeta(ctx, stateRoot, primaryDir, listing.metas, retainJobIDs, loadRetainedBranches)
	return removed + orphans, errors.Join(append(blocked, err)...)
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
	// An unanswered mount still needs settlement. Removal checks the
	// boundary again under both locks after the settler returns.
	found, err := sandboxDirectory(dir.project, dir.jobID)
	if !found && !errors.Is(err, ErrBranchMounted) {
		return false, err, nil
	}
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
	// Revalidate eligibility under the lifecycle owner so a retention snapshot
	// taken before preparation committed cannot authorize settlement or removal.
	latestRetained, err := loadRetainedBranches(ctx)
	if err != nil {
		releaseFileLocks()
		return false, nil, err
	}
	if _, keep := latestRetained[dir.jobID]; keep && !placedTreeSuperseded(stateRoot, dir.root) {
		releaseFileLocks()
		return false, nil, nil
	}
	if err := settleBeforeRemoval(ctx, settle, dir.project, dir.jobID, dir.root); err != nil {
		releaseFileLocks()
		return false, err, nil
	}
	if err := removeJobSandboxTreeAndMeta(dir.project, dir.jobID); err != nil {
		releaseFileLocks()
		if errors.Is(err, ErrBranchMounted) {
			return false, err, nil
		}
		return false, nil, err
	}
	releaseFileLocks()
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

func settleBeforeRemoval(ctx context.Context, settle SandboxSettler, project *os.Root, jobID, root string) error {
	if err := checkProject(project); err != nil {
		return err
	}
	if settle != nil {
		if err := settle(ctx, jobID, root); err != nil {
			return fmt.Errorf("settle worker %s before removal: %w", jobID, err)
		}
	}
	return checkProject(project)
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
	project *os.Root
	jobID   string
	root    string
}

type sandboxListing struct {
	projects []*os.Root
	jobs     []sandboxDir
	metas    []sandboxDir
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
	var listing sandboxListing
	for _, entry := range entries {
		name := entry.name
		if enginepaths.IsJobMetaDirName(name) {
			jobID := strings.TrimSuffix(name, enginepaths.JobMetaDirSuffix)
			if jobID == "" {
				continue
			}
			listing.metas = append(listing.metas, sandboxDir{
				project: project,
				jobID:   jobID,
				root:    filepath.Join(parent, name),
			})
			continue
		}
		listing.jobs = append(listing.jobs, sandboxDir{
			project: project,
			jobID:   name,
			root:    filepath.Join(parent, name),
		})
	}
	if len(listing.metas) == 0 {
		return listing, nil
	}
	haveJob := make(map[string]struct{}, len(listing.jobs))
	for _, job := range listing.jobs {
		haveJob[job.jobID] = struct{}{}
	}
	orphans := listing.metas[:0]
	for _, meta := range listing.metas {
		if _, ok := haveJob[meta.jobID]; ok {
			continue
		}
		orphans = append(orphans, meta)
	}
	listing.metas = orphans
	return listing, nil
}

func removeUnretainedOrphanMeta(
	ctx context.Context,
	stateRoot, primaryDir string,
	metas []sandboxDir,
	retainJobIDs map[string]struct{},
	loadRetainedBranches func(context.Context) (map[string]struct{}, error),
) (int, error) {
	removed := 0
	var blocked []error
	for _, meta := range metas {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		if _, keep := retainJobIDs[meta.jobID]; keep {
			continue
		}
		didRemove, err := reconcileOrphanMetaCandidate(ctx, stateRoot, primaryDir, meta, loadRetainedBranches)
		if err != nil {
			blocked = append(blocked, err)
			continue
		}
		if didRemove {
			removed++
		}
	}
	return removed, errors.Join(blocked...)
}

func sandboxDirectory(project *os.Root, name string) (bool, error) {
	info, err := adapter.BoundedLstatIn(project, name)
	if adapter.MountUnanswered(err) {
		return false, errors.Join(ErrBranchMounted, err)
	}
	if err != nil {
		return false, nil //nolint:nilerr // Only a missing entry remains.
	}
	if !info.IsDir() {
		return false, fmt.Errorf("expected worker directory: %s", name)
	}
	return true, nil
}

func orphanMeta(meta sandboxDir) (bool, error) {
	if found, err := sandboxDirectory(meta.project, filepath.Base(meta.root)); err != nil || !found {
		return false, err
	}
	found, err := sandboxDirectory(meta.project, meta.jobID)
	return !found && err == nil, err
}

func reconcileOrphanMetaCandidate(
	ctx context.Context,
	stateRoot, primaryDir string,
	meta sandboxDir,
	loadRetainedBranches func(context.Context) (map[string]struct{}, error),
) (bool, error) {
	releaseLifecycle, err := acquireBranchReconcile(ctx, meta.jobID)
	if err != nil {
		return false, err
	}
	defer releaseLifecycle()
	if orphan, err := orphanMeta(meta); err != nil || !orphan {
		return false, err
	}
	jobRoot := filepath.Join(filepath.Dir(meta.root), meta.jobID)
	if enginepaths.WorkerPlacementFolderOf(jobRoot) == "" && branchIsPlaced(stateRoot, jobRoot) {
		return false, nil
	}
	if err := BranchVolumeAvailable(stateRoot, jobRoot); err != nil {
		if errors.Is(err, ErrBranchVolumeUnavailable) {
			return false, nil
		}
		return false, err
	}
	releaseProvision, err := tryWorkspaceProvisionLock(meta.project, meta.jobID)
	if errors.Is(err, ErrBranchInUse) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	latestRetained, err := loadRetainedBranches(ctx)
	if err != nil {
		releaseProvision()
		return false, err
	}
	if _, keep := latestRetained[meta.jobID]; keep {
		releaseProvision()
		return false, nil
	}
	if orphan, err := orphanMeta(meta); err != nil || !orphan {
		releaseProvision()
		return false, err
	}
	if err := checkProject(meta.project); err != nil {
		releaseProvision()
		return false, err
	}
	if err := meta.project.RemoveAll(filepath.Base(meta.root)); err != nil {
		releaseProvision()
		return false, fmt.Errorf("remove orphan sandbox meta %s: %w", meta.root, err)
	}
	releaseProvision()
	removeHeldLocks(meta.project, meta.jobID)
	if err := forgetPlacedBranch(ctx, stateRoot, jobRoot); err != nil {
		return false, err
	}
	slog.InfoContext(ctx, "removed orphan worker sandbox meta",
		"project_dir", strings.TrimSpace(primaryDir),
		"job_id", meta.jobID,
		"path", meta.root,
	)
	return true, nil
}

func removeJobSandboxTreeAndMeta(project *os.Root, jobID string) error {
	if err := refuseMountedProject(project, jobID); err != nil {
		return err
	}
	if err := project.RemoveAll(jobID); err != nil {
		return fmt.Errorf("remove stale sandbox %s: %w", jobID, err)
	}
	if err := project.RemoveAll(jobID + enginepaths.JobMetaDirSuffix); err != nil {
		return fmt.Errorf("remove stale sandbox meta %s: %w", jobID, err)
	}
	return nil
}

func sandboxDirModTime(dir sandboxDir) (time.Time, error) {
	info, err := adapter.BoundedLstatIn(dir.project, dir.jobID)
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}
