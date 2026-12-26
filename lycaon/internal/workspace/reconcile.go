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
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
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
	if err != nil {
		return 0, err
	}
	retainJobIDs, err := loadRetainedBranches(ctx)
	if err != nil {
		return 0, err
	}
	sort.Slice(listing, func(i, j int) bool {
		modI, errI := sandboxDirModTime(listing[i].root)
		modJ, errJ := sandboxDirModTime(listing[j].root)
		if errI != nil {
			return false
		}
		if errJ != nil {
			return true
		}
		return modI.Before(modJ)
	})
	var blocked []error
	for _, dir := range listing {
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
	releaseUse, err := tryExclusiveBranchUse(dir.root)
	if errors.Is(err, ErrBranchInUse) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	releaseProvision, err := tryWorkspaceProvisionLock(dir.root)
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
		info, err := adapter.BoundedLstat(dir.root)
		if err == nil {
			return !dir.metadataOnly && info.IsDir(), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		if enginepaths.WorkerPlacementFolderOf(dir.root) == "" && branchIsPlaced(stateRoot, dir.root) {
			return false, nil
		}
		_, err = os.Lstat(enginepaths.MetaDirForBranchRoot(dir.root))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	}
	if ok, err := eligible(); !ok {
		releaseFileLocks()
		return false, nil, err
	}
	if err := settleBeforeRemoval(ctx, settle, dir.jobID, dir.root); err != nil {
		releaseFileLocks()
		return false, err, nil
	}
	if ok, err := eligible(); !ok {
		releaseFileLocks()
		return false, nil, err
	}
	metadata, err := removeJobSandboxTreeAndMeta(ctx, dir.root)
	releaseFileLocks()
	if err != nil {
		return false, err, nil
	}
	if metadata != metadataGone {
		return metadata == metadataKept, nil, nil
	}
	removeBranchLocks(dir.root)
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

func settleBeforeRemoval(ctx context.Context, settle SandboxSettler, jobID, root string) error {
	if settle != nil {
		if err := settle(ctx, jobID, root); err != nil {
			return fmt.Errorf("settle worker %s before removal: %w", jobID, err)
		}
	}
	return RefuseMountedBranch(root)
}

// ErrBranchMounted refuses to delete through a filesystem still mounted in a branch tree.
var ErrBranchMounted = errors.New("worker branch tree is mounted")

// RefuseMountedBranch fails while a mount boundary remains at a branch root or at a per-root
// directory beneath it. It reads kernel facts, so it holds even when records are missing:
// recursive removal through a live mount would delete the worker's result.
func RefuseMountedBranch(root string) error {
	mounted, err := adapter.MountBoundaryPresent(root)
	if err != nil {
		return err
	}
	if mounted {
		return fmt.Errorf("%w: %s", ErrBranchMounted, root)
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrBranchMounted, root, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		child := filepath.Join(root, entry.Name())
		mounted, err := adapter.MountBoundaryPresent(child)
		if err != nil {
			return err
		}
		if mounted {
			return fmt.Errorf("%w: %s", ErrBranchMounted, child)
		}
	}
	return nil
}

type sandboxDir struct {
	jobID        string
	root         string
	metadataOnly bool
}

// The tree and its adjacent record describe one candidate, including
// when a previous cleanup removed the tree but stopped before the record.
func listSandboxEntries(branchRoot, primaryDir string) ([]sandboxDir, error) {
	parent := enginepaths.ProjectBranchDir(branchRoot, primaryDir)
	entries, err := os.ReadDir(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	trees := make(map[string]bool)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		job, meta := strings.CutSuffix(entry.Name(), enginepaths.JobMetaDirSuffix)
		if job != "" {
			trees[job] = trees[job] || !meta
		}
	}
	dirs := make([]sandboxDir, 0, len(trees))
	for job, present := range trees {
		dirs = append(dirs, sandboxDir{jobID: job, root: filepath.Join(parent, job), metadataOnly: !present})
	}
	return dirs, nil
}

func removeJobSandboxTreeAndMeta(ctx context.Context, root string) (metadataResult, error) {
	if strings.TrimSpace(root) == "" {
		return metadataKept, fmt.Errorf("sandbox root required")
	}
	if err := removeReleasedTree(ctx, root, nil); err != nil {
		return metadataKept, err
	}
	return removeBranchMetadata(ctx, root, disposeMetadata, nil)
}

func sandboxDirModTime(root string) (time.Time, error) {
	info, err := adapter.BoundedLstat(root)
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}
