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

// ReleaseStoppedBranch proves that a stopped worker's view and programs are gone, and returns the record
// of the work of a lost view, if any. Files that cannot be read or moved do not hold up the stop: they
// stay in the branch, and its removal asks again. A branch that is still there can be captured again.
func (m *Manager) ReleaseStoppedBranch(ctx context.Context, root string) (*recovery.InterruptedWorkingRecord, error) {
	recovered, err := m.SettleBranchRuntime(ctx, root)
	if err != nil {
		var blocked *recovery.RuntimeBlockedError
		if !errors.As(err, &blocked) || !blocked.Report.OnlyFilesUnsettled() {
			return nil, err
		}
		slog.WarnContext(ctx, "a stopped round's files stay in its workspace", "workspace", root, "err", err)
		return nil, RefuseMountedBranch(root)
	}
	if err := RefuseMountedBranch(root); err != nil {
		return nil, err
	}
	present, err := BranchTreePresent(root)
	if err != nil {
		slog.WarnContext(ctx, "a stopped round's workspace cannot be read; it stays", "workspace", root, "err", err)
		return recovered, nil
	}
	if m.recovery != nil && present && adapter.HasStatManifest(enginepaths.StatManifestForBranchRoot(root)) {
		return recovered, m.offerMaterializedBranch(filepath.Clean(root))
	}
	return recovered, nil
}

// keepTree moves a tree's changes to the recovery folder, or the whole tree if they could not be listed.
func keepTree(ctx context.Context, coordinator func() (*recovery.Coordinator, error), jobID, root string, delta treeDelta) (*recovery.InterruptedWorkingRecord, error) {
	coord, err := coordinator() //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if err != nil {
		return nil, unresolvedRetention(jobID, delta.viewID, root, err)
	}
	var record *recovery.InterruptedWorkingRecord
	err = delta.unlisted
	switch {
	case delta.unlisted == nil:
		record, err = coord.PreserveChangedWorkingFiles(jobID, delta.viewID, "changed paths of a worker's workspace that was removed", delta.changed)
	case ctx.Err() != nil:
		// The caller gave up; this says nothing about the baseline.
	default:
		record, err = coord.PreserveWholeWorkingTree(jobID, delta.viewID, fmt.Sprintf("changes of a worker's workspace that was removed could not be listed: %v", delta.unlisted), root)
	}
	if err != nil {
		return nil, unresolvedRetention(jobID, delta.viewID, root, err)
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

// changedSinceBaseline lists the changes of a tree of an earlier format.
func changedSinceBaseline(ctx context.Context, root string, meta JobMeta, unsealed UnsealedBaseline) ([]recovery.ChangedWorkingFile, error) {
	primary := unsealed.Primary
	primary.IsPrimary = true
	roots := []projectroot.RootRef{primary}
	if len(meta.Roots) > 0 {
		layout, err := layoutFromJobMeta(meta)
		if err != nil {
			return nil, err
		}
		roots = layout.Roots
	}
	return changedWorkingFiles(ctx, root, unsealed.Path, roots)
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
			Reason: fmt.Sprintf("keep the changed paths of a worker's workspace: %v", err), Cause: err,
		},
	}}
}
