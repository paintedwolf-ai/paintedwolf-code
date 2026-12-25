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

// SandboxSettler proves nothing recorded can still reach a worker's data and that its
// work is held outside the sandbox. An error keeps the sandbox, and the settler retains the
// state a later retry resumes from.
type SandboxSettler func(ctx context.Context, hold *BranchHold) (RemovalConsent, error)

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
	sort.Slice(listing.jobs, func(i, j int) bool {
		modI, errI := sandboxDirModTime(listing.jobs[i].root)
		modJ, errJ := sandboxDirModTime(listing.jobs[j].root)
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
	if err != nil {
		return removed, errors.Join(append(blocked, err)...)
	}
	return removed + orphans, errors.Join(blocked...)
}

func reconcileStaleSandboxCandidate(
	ctx context.Context,
	stateRoot, primaryDir string,
	dir sandboxDir,
	settle SandboxSettler,
	loadRetainedBranches func(context.Context) (map[string]struct{}, error),
) (removed bool, blockedErr error, fatalErr error) {
	hold, err := holdBranchOncePrepared(ctx, dir.root)
	if errors.Is(err, ErrBranchInUse) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	defer hold.Release()
	if _, err := adapter.BoundedLstat(dir.root); errors.Is(err, os.ErrNotExist) {
		hold.gone = true
		return false, nil, nil
	}
	// Revalidate eligibility under the hold so a retention snapshot taken before
	// preparation committed cannot authorize settlement or removal.
	latestRetained, err := loadRetainedBranches(ctx)
	if err != nil {
		return false, nil, err
	}
	if _, keep := latestRetained[dir.jobID]; keep && !placedTreeSuperseded(stateRoot, dir.root) {
		return false, nil, nil
	}
	if blockedErr, fatalErr := removeSettledBranch(ctx, stateRoot, hold, settle); blockedErr != nil || fatalErr != nil {
		return false, blockedErr, fatalErr
	}
	slog.InfoContext(ctx, "removed stale worker sandbox",
		"project_dir", strings.TrimSpace(primaryDir),
		"job_id", dir.jobID,
		"path", dir.root,
	)
	return true, nil, nil
}

// removeSettledBranch removes a held branch that no state retains. blockedErr says why the branch stays.
func removeSettledBranch(ctx context.Context, stateRoot string, hold *BranchHold, settle SandboxSettler) (blockedErr, fatalErr error) {
	consent, err := RemovalConsent{}, errNoRemovalConsent
	if settle != nil {
		consent, err = settle(ctx, hold)
	}
	if err == nil && consent.hold != hold {
		err = errNoRemovalConsent
	}
	if err == nil {
		err = RefuseMountedBranch(hold.Root())
	}
	if err != nil {
		return fmt.Errorf("settle worker %s before removal: %w", hold.JobID(), err), nil
	}
	if err := consent.removeBranch(); err != nil {
		return nil, err
	}
	return nil, forgetRemovedBranch(ctx, stateRoot, hold)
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
	jobID string
	root  string
}

type sandboxListing struct {
	jobs  []sandboxDir
	metas []sandboxDir
}

func listSandboxEntries(branchRoot, primaryDir string) (sandboxListing, error) {
	parent := enginepaths.ProjectBranchDir(branchRoot, primaryDir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		if os.IsNotExist(err) {
			return sandboxListing{}, nil
		}
		return sandboxListing{}, err
	}
	var listing sandboxListing
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := strings.TrimSpace(entry.Name())
		if name == "" {
			continue
		}
		if enginepaths.IsJobMetaDirName(name) {
			jobID := strings.TrimSuffix(name, enginepaths.JobMetaDirSuffix)
			if jobID == "" {
				continue
			}
			listing.metas = append(listing.metas, sandboxDir{
				jobID: jobID,
				root:  filepath.Join(parent, name),
			})
			continue
		}
		listing.jobs = append(listing.jobs, sandboxDir{
			jobID: name,
			root:  filepath.Join(parent, name),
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
	for _, meta := range metas {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		if _, keep := retainJobIDs[meta.jobID]; keep {
			continue
		}
		didRemove, err := reconcileOrphanMetaCandidate(ctx, stateRoot, primaryDir, meta, loadRetainedBranches)
		if err != nil {
			return removed, err
		}
		if didRemove {
			removed++
		}
	}
	return removed, nil
}

func reconcileOrphanMetaCandidate(
	ctx context.Context,
	stateRoot, primaryDir string,
	meta sandboxDir,
	loadRetainedBranches func(context.Context) (map[string]struct{}, error),
) (bool, error) {
	jobRoot := filepath.Join(filepath.Dir(meta.root), meta.jobID)
	hold, err := holdBranchOncePrepared(ctx, jobRoot)
	if errors.Is(err, ErrBranchInUse) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer hold.Release()
	if _, err := os.Lstat(jobRoot); !errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if _, err := os.Lstat(meta.root); errors.Is(err, os.ErrNotExist) {
		hold.gone = true
		return false, nil
	}
	if enginepaths.WorkerPlacementFolderOf(jobRoot) == "" && branchIsPlaced(stateRoot, jobRoot) {
		return false, nil
	}
	latestRetained, err := loadRetainedBranches(ctx)
	if err != nil {
		return false, err
	}
	if _, keep := latestRetained[meta.jobID]; keep {
		return false, nil
	}
	if err := removeBranchRecord(jobRoot); err != nil {
		return false, err
	}
	if err := forgetRemovedBranch(ctx, stateRoot, hold); err != nil {
		return false, err
	}
	slog.InfoContext(ctx, "removed orphan worker sandbox meta",
		"project_dir", strings.TrimSpace(primaryDir),
		"job_id", meta.jobID,
		"path", meta.root,
	)
	return true, nil
}

func sandboxDirModTime(root string) (time.Time, error) {
	info, err := adapter.BoundedLstat(root)
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}
