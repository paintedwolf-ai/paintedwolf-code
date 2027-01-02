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
	return m.retainCanceledWork(ctx, jobID, root, baselinePath, primary, func(ctx context.Context) ([]recovery.ChangedWorkingFile, error) {
		return materializedChangedWorkingFiles(ctx, m.placement.stateRoot, root)
	})
}

// RetainHeldCanceledWork is RetainCanceledWork for a caller that already holds the folder gate.
func (m *Manager) RetainHeldCanceledWork(ctx context.Context, held HeldFolder, jobID, baselinePath string, primary projectroot.RootRef) (*recovery.InterruptedWorkingRecord, error) {
	if held.root == "" {
		return nil, ErrBranchRetained
	}
	return m.retainCanceledWork(ctx, jobID, held.root, baselinePath, primary, func(ctx context.Context) ([]recovery.ChangedWorkingFile, error) {
		return materializedChangedWorkingFilesIn(ctx, m.placement.stateRoot, held)
	})
}

func (m *Manager) retainCanceledWork(
	ctx context.Context,
	jobID, root, baselinePath string,
	primary projectroot.RootRef,
	listMaterialized func(context.Context) ([]recovery.ChangedWorkingFile, error),
) (*recovery.InterruptedWorkingRecord, error) {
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
			changed, err = listMaterialized(ctx)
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

// FilesPlace says where the files of a worker's round are.
type FilesPlace string

const (
	// FilesInFolder are in the worker's folder, which can be read.
	FilesInFolder FilesPlace = "folder"
	// FilesMounted are in the worker's folder while its view is mounted. What no checkpoint holds goes to
	// the recovery folder when it is unmounted, unless the worker continues.
	FilesMounted FilesPlace = "mounted"
	// FilesUnmounted are in our storage, and the worker's next round has them.
	FilesUnmounted FilesPlace = "unmounted"
	// FilesRecovered are in the recovery folder.
	FilesRecovered FilesPlace = "recovered"
	// FilesGone are in none of these.
	FilesGone FilesPlace = "gone"
)

// WorkerFiles is where the files of a worker's round are.
type WorkerFiles struct {
	Place FilesPlace
	// Folder can be read now if the files are in it. For a mounted view it is the recovery folder they
	// would go to.
	Folder string
	// Paths are the changed files the recovery folder has.
	Paths []string
	// Partial says that more files may have changed than Paths names.
	Partial bool
}

// WorkerFiles finds the files of round jobID of the worker whose folder is root.
func (m *Manager) WorkerFiles(root, jobID string) WorkerFiles {
	if m == nil || strings.TrimSpace(root) == "" {
		return WorkerFiles{Place: FilesGone}
	}
	round := recovery.RoundID(jobID)
	if m.recovery != nil && strings.TrimSpace(jobID) != "" {
		if records, err := m.recovery.ListInterruptedRecordsForRound(recovery.WorkspaceID(BranchName(root)), round); err == nil && len(records) != 0 {
			return RecoveredFiles(records...)
		}
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if err == nil && meta.PreparationKind == adapter.PreparationMounted {
		if meta.folderState() == folderMounted && m.recovery != nil {
			return WorkerFiles{Place: FilesMounted, Folder: m.recovery.InterruptedRoundFolder(recovery.WorkspaceID(BranchName(root)), round)}
		}
		return WorkerFiles{Place: FilesUnmounted}
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return WorkerFiles{Place: FilesGone}
	}
	return WorkerFiles{Place: FilesInFolder, Folder: root}
}

// LastingFolder is the worker folder root if its files can be read there as long as it exists, and empty
// for a view, which is unmounted between rounds.
func LastingFolder(root string) string {
	if meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root)); err != nil || meta.PreparationKind == adapter.PreparationMounted {
		return ""
	}
	return root
}

// RecoveredFiles is where records, of which there is at least one, moved the files of a round.
func RecoveredFiles(records ...recovery.InterruptedWorkingRecord) WorkerFiles {
	folder := records[0].QuarantineDir
	if len(records) > 1 {
		folder = filepath.Dir(folder)
	}
	var paths []string
	partial := false
	seen := make(map[string]struct{})
	for _, rec := range records {
		partial = partial || rec.UnknownScope
		for _, p := range rec.AffectedPaths {
			if _, ok := seen[p.Rel]; p.Rel == "" || ok {
				continue
			}
			seen[p.Rel] = struct{}{}
			paths = append(paths, p.Rel)
		}
	}
	return WorkerFiles{Place: FilesRecovered, Folder: folder, Paths: paths, Partial: partial}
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
