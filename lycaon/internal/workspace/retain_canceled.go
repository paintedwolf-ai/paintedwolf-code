package workspace

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

var errNoRecoveryCoordinator = errors.New("no recovery coordinator to retain work in")

// StoppedBranch is the branch of a worker that was stopped.
type StoppedBranch struct {
	JobID, Root, BaselinePath string
	// Primary is the task's root, which qualifies changed paths when the branch recorded no layout.
	Primary projectroot.RootRef
	// Stays says that a later round goes on in the branch.
	Stays bool
	// Unpublished says that the branch may hold changes no checkpoint has.
	Unpublished bool
}

// ReleaseStoppedBranch releases a stopped worker's view and returns the record of the work it moved to
// the recovery folder, if any. A checkpoint is published while the view is held, so only what could not be
// published goes there. A branch that stays afterwards can be captured or rebuilt again.
func (m *Manager) ReleaseStoppedBranch(ctx context.Context, branch StoppedBranch) (*recovery.InterruptedWorkingRecord, error) {
	recovered, err := m.SettleBranchRuntime(ctx, branch.Root)
	if err != nil {
		return nil, err
	}
	if err := RefuseMountedBranch(branch.Root); err != nil {
		return nil, err
	}
	if branch.Unpublished {
		retained, err := m.RetainCanceledWork(ctx, branch)
		if err != nil {
			return nil, err
		}
		if retained != nil {
			recovered = retained
		}
	}
	present, err := BranchTreePresent(branch.Root)
	if err != nil {
		return nil, err
	}
	if m.recovery != nil && present && adapter.HasStatManifest(enginepaths.StatManifestForBranchRoot(branch.Root)) {
		return recovered, m.offerMaterializedBranch(filepath.Clean(branch.Root))
	}
	return recovered, nil
}

// RetainCanceledWork keeps the bytes of a canceled materialized worker's changed paths before
// its tree may be deleted, and returns their record if there were any. A mounted view is skipped:
// settlement already salvaged its delta. A tree whose changes cannot be listed is kept whole with
// unknown scope, because a baseline that may never return must not stop the cancel. A failure to
// retain leaves the tree in place and reports the worker unresolved.
func (m *Manager) RetainCanceledWork(ctx context.Context, branch StoppedBranch) (*recovery.InterruptedWorkingRecord, error) {
	jobID, root := branch.JobID, branch.Root
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	viewID, primary := jobID, branch.Primary
	primary.IsPrimary = true
	roots := []projectroot.RootRef{primary}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, unresolvedRetention(jobID, viewID, root, err)
	case meta.PreparationKind == adapter.PreparationMounted:
		return nil, nil
	default:
		if strings.TrimSpace(meta.ViewID) != "" {
			viewID = meta.ViewID
		}
		layout, err := layoutFromJobMeta(meta)
		if err != nil {
			return nil, unresolvedRetention(jobID, viewID, root, err)
		}
		roots = layout.Roots
	}
	if m.recovery == nil {
		return nil, unresolvedRetention(jobID, viewID, root, errNoRecoveryCoordinator)
	}
	changed, err := changedWorkingFilesOf(ctx, root, branch.BaselinePath, roots)
	return keepTree(ctx, m.keepingCoordinator, branch, viewID, changed, err)
}

// keepTree moves a tree's changes to the recovery folder, or the whole tree if they could not be listed.
func keepTree(ctx context.Context, coordinator func() (*recovery.Coordinator, error), branch StoppedBranch, viewID string, changed []recovery.ChangedWorkingFile, unlisted error) (*recovery.InterruptedWorkingRecord, error) {
	coord, err := coordinator() //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if err != nil {
		return nil, unresolvedRetention(branch.JobID, viewID, branch.Root, err)
	}
	after := recovery.TreeRemoved
	if branch.Stays {
		after = recovery.TreeStays
	}
	var record *recovery.InterruptedWorkingRecord
	err = unlisted
	switch {
	case unlisted == nil:
		record, err = coord.PreserveChangedWorkingFiles(branch.JobID, viewID, "changed paths of a worker that ended", changed, after)
	case ctx.Err() != nil:
		// The caller gave up; this says nothing about the baseline.
	default:
		record, err = coord.PreserveWholeWorkingTree(branch.JobID, viewID, fmt.Sprintf("changes of a worker that ended could not be listed: %v", unlisted), branch.Root, after)
	}
	if branch.Stays && errors.Is(err, syscall.ENOSPC) {
		// The tree itself still holds the work, and is compared again before it is removed.
		slog.WarnContext(ctx, "no room to copy a round's changes; they stay in its workspace", "job_id", branch.JobID, "err", err)
		return nil, nil
	}
	if err != nil {
		return nil, unresolvedRetention(branch.JobID, viewID, branch.Root, err)
	}
	return record, nil
}

func (m *Manager) keepingCoordinator() (*recovery.Coordinator, error) {
	if m.recovery != nil {
		return m.recovery, nil
	}
	if strings.TrimSpace(m.branchRoot) == "" {
		return nil, errNoRecoveryCoordinator
	}
	return m.CheckpointCoordinator()
}

// HoldSpaceReserve sets that room aside, and reports whether it is there or not needed.
func (m *Manager) HoldSpaceReserve() bool {
	return m.recovery == nil || m.recovery.HoldSpaceReserve()
}

// ReleaseSpaceReserve frees the room set aside for finishing a cancel on a full volume.
func (m *Manager) ReleaseSpaceReserve() bool {
	return m.recovery != nil && m.recovery.ReleaseSpaceReserve()
}

// changedWorkingFilesOf uses the stat manifest of a branch that has one; an earlier format's branch
// still carries the baseline that lists its changes.
func changedWorkingFilesOf(ctx context.Context, root, baselinePath string, roots []projectroot.RootRef) ([]recovery.ChangedWorkingFile, error) {
	if adapter.HasStatManifest(enginepaths.StatManifestForBranchRoot(root)) {
		return materializedChangedWorkingFiles(ctx, root)
	}
	return changedWorkingFiles(ctx, root, baselinePath, roots)
}

func changedWorkingFiles(ctx context.Context, root, baselinePath string, roots []projectroot.RootRef) ([]recovery.ChangedWorkingFile, error) {
	baseline, err := workspacebaseline.Open(ctx, baselinePath, workspacebaseline.ContentStore(baselinePath))
	if err != nil {
		return nil, err
	}
	defer func() { _ = baseline.Close() }()
	var changed []recovery.ChangedWorkingFile
	err = baseline.EachChange(ctx, roots, root, func(path string) error {
		location, err := workspacebaseline.LocateInBranch(roots, root, path)
		if err != nil {
			return err
		}
		present, err := entryInBranchTree(root, location.Abs)
		if err != nil {
			return err
		}
		file := recovery.ChangedWorkingFile{Path: layeredfs.QualifiedPath{RootID: location.RootID, Rel: location.Rel}}
		if present {
			file.Source = location.Abs
		}
		changed = append(changed, file)
		return nil
	})
	return changed, err
}

// entryInBranchTree reports whether abs names an entry held by the tree itself. A symlink above
// it means the entry lives wherever the link points, which is never the worker's to retain;
// the link is its own changed path.
func entryInBranchTree(root, abs string) (bool, error) {
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return false, err
	}
	dir := root
	for _, part := range strings.Split(filepath.Dir(rel), string(filepath.Separator)) {
		if part == "." {
			continue
		}
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if entryAbsent(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !info.IsDir() {
			return false, nil
		}
	}
	_, err = os.Lstat(abs)
	if entryAbsent(err) {
		return false, nil
	}
	return err == nil, err
}

func entryAbsent(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func unresolvedRetention(jobID, viewID, root string, err error) error {
	return &recovery.RuntimeBlockedError{Report: recovery.WorkerRuntimeReport{
		WorkerID: jobID, ViewID: viewID, Disposition: recovery.RuntimeUnresolved, Reason: recovery.ReasonSalvageFailed,
		Err: &recovery.UnresolvedSettlementError{
			WorkerID: jobID, ViewID: viewID, RetainedCustody: true, RetainedStorageRefs: []string{root},
			Reason: fmt.Sprintf("retain changed paths of canceled worker: %v", err), Cause: err,
		},
	}}
}
