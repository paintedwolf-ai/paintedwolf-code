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
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

var errNoRecoveryCoordinator = errors.New("no recovery coordinator to retain work in")

// ReleaseStoppedBranch proves that a stopped worker's view and programs are gone. Files that cannot be
// read or moved do not hold up the stop: they stay in the branch, and its removal asks again. A record
// that was not read does: its view or programs may still run, so the stop stays open and is tried again.
// A branch that stays is offered to its next round, or rebuilt for it if its view is gone, because the
// round could not publish otherwise.
func (m *Manager) ReleaseStoppedBranch(ctx context.Context, jobID, root string, stays bool) error {
	if err := m.SettleBranchRuntime(ctx, root); err != nil {
		var blocked *recovery.RuntimeBlockedError
		if !errors.As(err, &blocked) || !blocked.Report.OnlyFilesUnsettled() {
			return err
		}
		slog.WarnContext(ctx, "a stopped round's files stay in its workspace", "job_id", jobID, "workspace", root, "err", err)
		if err := RefuseMountedBranch(root); err != nil {
			return err
		}
		err := m.leaveForRebuild(root)
		if errors.Is(err, recovery.ErrCorruptRecoveryMetadata) {
			return nil // The next round reads the same damaged record and is refused.
		}
		return err
	}
	if err := RefuseMountedBranch(root); err != nil {
		return err
	}
	if stays && adapter.HasStatManifest(enginepaths.StatManifestForBranchRoot(root)) {
		return m.offerMaterializedBranch(filepath.Clean(root))
	}
	return nil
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

// ReleaseSpaceReserve frees the room set aside for finishing a cancel on a full volume.
func (m *Manager) ReleaseSpaceReserve() bool {
	return m.recovery != nil && m.recovery.ReleaseSpaceReserve()
}

var errNoBaseline = errors.New("no record names what the workspace started from")

// changedSinceBaseline lists the changes of a tree of an earlier format.
func changedSinceBaseline(ctx context.Context, root string, meta JobMeta, unsealed UnsealedBaseline) ([]recovery.ChangedWorkingFile, error) {
	if unsealed.Path == "" {
		return nil, errNoBaseline
	}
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
	if err != nil {
		return nil, err
	}
	if len(roots) <= 1 {
		return changed, nil
	}
	targets, err := branchTargetDirs(root, grantsForSources(roots))
	if err != nil {
		return nil, err
	}
	unmapped, err := unmappedBranchFiles(ctx, root, targets)
	if err != nil {
		return nil, err
	}
	return append(changed, unmapped...), nil
}

// unmappedBranchFiles lists every non-directory entry under branchRoot outside the mapped project folders.
// removeTree deletes all of branchRoot, so anything beside those folders counts as an uncheckpointed change.
func unmappedBranchFiles(ctx context.Context, branchRoot string, targets map[string]string) ([]recovery.ChangedWorkingFile, error) {
	cleanRoot := filepath.Clean(branchRoot)
	mapped := make(map[string]bool, len(targets))
	for _, dir := range targets {
		cleanDir := filepath.Clean(dir)
		if cleanDir == cleanRoot {
			return nil, nil
		}
		mapped[cleanDir] = true
	}
	var out []recovery.ChangedWorkingFile
	err := sandbox.WalkEntireTree(ctx, cleanRoot, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		if entry.IsDir {
			if mapped[filepath.Clean(entry.Abs)] {
				return sandbox.SurveySkipDir, nil
			}
			return sandbox.SurveyContinue, nil
		}
		out = append(out, recovery.ChangedWorkingFile{
			Path:   layeredfs.QualifiedPath{Rel: entry.Rel},
			Source: entry.Abs,
		})
		return sandbox.SurveyContinue, nil
	})
	return out, err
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
	reason := fmt.Sprintf("the workspace stays, because its files could not be kept: %v", err)
	if errors.Is(err, syscall.ENOSPC) {
		reason = fmt.Sprintf("the workspace stays, because its volume has no room to keep its files; free some space and open the project again: %v", err)
	}
	return &recovery.RuntimeBlockedError{Report: recovery.WorkerRuntimeReport{
		WorkerID: jobID, ViewID: viewID, Disposition: recovery.RuntimeUnresolved, Reason: recovery.ReasonSalvageFailed,
		Err: &recovery.UnresolvedSettlementError{
			WorkerID: jobID, ViewID: viewID, RetainedCustody: true, RetainedStorageRefs: []string{root},
			Reason: reason, Cause: err,
		},
	}}
}
