package workspace

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

var errNoRecoveryCoordinator = errors.New("no recovery coordinator to retain work in")

// RetainCanceledWork keeps the bytes of a canceled materialized worker's changed paths before
// its tree may be deleted. A mounted view is skipped: settlement already salvaged its delta.
// A tree whose changes or repositories cannot be listed is kept whole with unknown scope, because a
// baseline or a record that may never return must not stop the cancel. A failure to retain leaves the tree in place
// and reports the worker unresolved. primary is the task's root, which qualifies changed paths
// when the branch recorded no layout.
func (m *Manager) RetainCanceledWork(ctx context.Context, jobID, root, baselinePath string, primary projectroot.RootRef) (*recovery.InterruptedWorkingRecord, error) {
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	viewID := jobID
	primary.IsPrimary = true
	roots := []projectroot.RootRef{primary}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, unresolvedRetention(jobID, viewID, root, err)
	case meta.folderState() == folderMounted || meta.folderState() == folderSettled && meta.PreparationKind == adapter.PreparationMounted:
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
	coord := m.recovery
	manifest, err := adapter.HasStatManifest(enginepaths.StatManifestForBranchRoot(root))
	var changed []recovery.ChangedWorkingFile
	var repositories map[string]string
	unread := "changes of a canceled worker could not be listed"
	if err == nil {
		if manifest || meta.RequiresCopyBase() {
			changed, err = materializedChangedWorkingFiles(ctx, m.placement.stateRoot, root)
		} else {
			changed, err = changedWorkingFiles(ctx, root, baselinePath, roots)
		}
	}
	if err == nil {
		if repositories, err = unsavedRepositories(ctx, m.placement.stateRoot, root, roots, meta); err != nil {
			unread = "Git state of a canceled worker could not be read"
		}
	}
	var rec *recovery.InterruptedWorkingRecord
	switch {
	case err == nil:
		rec, err = coord.PreserveChangedWorkingFiles(recovery.WorkspaceID(BranchName(root)), recovery.RoundID(jobID), viewID, "changed paths of a canceled worker", changed, repositories)
	case ctx.Err() != nil:
		// The caller gave up; this says nothing about the baseline.
	default:
		rec, err = coord.PreserveWholeWorkingTree(recovery.WorkspaceID(BranchName(root)), recovery.RoundID(jobID), viewID, fmt.Sprintf("%s: %v", unread, err), root)
	}
	if err != nil {
		return nil, unresolvedRetention(jobID, viewID, root, err)
	}
	if coord.HasSpaceReserve() && meta.folderState() == folderMaterialized && manifest {
		m.offerMaterializedBranch(filepath.Clean(root), jobID, meta)
	}
	return rec, nil
}

// RecordUnkeptSpecials names the pipes and sockets a canceled copied worker leaves, when a checkpoint
// holds everything else it changed. Settling a mounted view records its own.
func (m *Manager) RecordUnkeptSpecials(ctx context.Context, jobID, root string) error {
	if m.recovery == nil {
		return nil
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if meta.PreparationKind == adapter.PreparationMounted {
		return nil
	}
	if manifest, err := adapter.HasStatManifest(enginepaths.StatManifestForBranchRoot(root)); err != nil || !manifest {
		return err
	}
	specials, err := materializedSpecials(ctx, m.placement.stateRoot, root)
	if err != nil {
		return err
	}
	return m.recovery.RecordUnkeptSpecials(recovery.WorkspaceID(BranchName(root)), recovery.RoundID(jobID), cmp.Or(strings.TrimSpace(meta.ViewID), jobID), meta.LastPublishedCheckpointID, specials)
}

// ReleaseSpaceReserve frees the room set aside for finishing a cancel on a full volume.
func (m *Manager) ReleaseSpaceReserve() bool {
	return m.recovery != nil && m.recovery.ReleaseSpaceReserve()
}

// RecoveredWork is what the recovery folder holds of one round.
type RecoveredWork struct {
	Folder string
	Paths  []string
}

// RecoveredWork finds what is already preserved of a round in the recovery folder, for example by
// settling its mounted view or by startup view recovery.
func (m *Manager) RecoveredWork(root, jobID string) (RecoveredWork, bool) {
	if m == nil || m.recovery == nil || strings.TrimSpace(jobID) == "" {
		return RecoveredWork{}, false
	}
	records, err := m.recovery.ListInterruptedRecordsForRound(recovery.WorkspaceID(BranchName(root)), recovery.RoundID(jobID))
	if err != nil || len(records) == 0 {
		return RecoveredWork{}, false
	}
	folder := records[0].QuarantineDir
	if len(records) > 1 {
		folder = filepath.Dir(folder)
	}
	var paths []string
	seen := make(map[string]struct{})
	for _, rec := range records {
		for _, p := range rec.AffectedPaths {
			if p.Rel == "" {
				continue
			}
			if _, ok := seen[p.Rel]; !ok {
				seen[p.Rel] = struct{}{}
				paths = append(paths, p.Rel)
			}
		}
	}
	return RecoveredWork{Folder: folder, Paths: paths}, true
}

// MountedRecoveryFolder is where settling the mounted view of root keeps what no checkpoint holds.
func (m *Manager) MountedRecoveryFolder(root, jobID string) (string, bool) {
	if m == nil || m.recovery == nil {
		return "", false
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if err != nil || meta.folderState() != folderMounted {
		return "", false
	}
	return m.recovery.InterruptedRoundFolder(recovery.WorkspaceID(BranchName(root)), recovery.RoundID(jobID)), true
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
		info, err := workspacebaseline.BranchEntryInfo(root, location.Abs)
		if err != nil {
			return err
		}
		file := recovery.ChangedWorkingFile{Path: layeredfs.QualifiedPath{RootID: location.RootID, Rel: location.Rel}}
		if info != nil {
			file.Source = location.Abs
		}
		changed = append(changed, file)
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The changes leave out sockets and pipes, except one that replaced a file.
	err = workspacebaseline.Branch(roots, root)(ctx, func(file workspacebaseline.CaptureFile) error {
		special := recovery.ChangedWorkingFile{Path: layeredfs.QualifiedPath{RootID: file.RootID, Rel: file.ScopeRel}, Source: file.Abs}
		if layeredfs.KindFromMode(file.Info.Mode()).IsSpecial() && !slices.Contains(changed, special) {
			changed = append(changed, special)
		}
		return nil
	})
	return changed, err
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
