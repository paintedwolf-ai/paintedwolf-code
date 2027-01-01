package worker

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// SpaceReserveReleaser frees room set aside for finishing a cancel on a full volume.
type SpaceReserveReleaser interface {
	ReleaseSpaceReserve() bool
}

var _ SpaceReserveReleaser = (*workspace.Manager)(nil)

// WorkerRuntimeSettler proves a worker's view and writers are gone before cancellation commits.
type WorkerRuntimeSettler interface {
	SettleBranchRuntime(ctx context.Context, root string, publish func()) workspace.RuntimeSettlement
}

var _ WorkerRuntimeSettler = (*workspace.Manager)(nil)

// CanceledWorkRetainer keeps a canceled worker's unpromoted bytes before its tree is deleted.
type CanceledWorkRetainer interface {
	RetainCanceledWork(ctx context.Context, jobID, root, baselinePath string, primary projectroot.RootRef) (*recovery.InterruptedWorkingRecord, error)
}

// UnkeptSpecialsRecorder names what no checkpoint can hold of a canceled worker's saved work.
type UnkeptSpecialsRecorder interface {
	RecordUnkeptSpecials(ctx context.Context, jobID, root string) error
}

// RecoveredWorkReader finds what is already preserved of a job in the recovery folder.
type RecoveredWorkReader interface {
	RecoveredWork(root, jobID string) (workspace.RecoveredWork, bool)
	// MountedRecoveryFolder is where settling the mounted view of root keeps what no checkpoint holds.
	MountedRecoveryFolder(root, jobID string) (string, bool)
}

var _ CanceledWorkRetainer = (*workspace.Manager)(nil)
var _ UnkeptSpecialsRecorder = (*workspace.Manager)(nil)
var _ RecoveredWorkReader = (*workspace.Manager)(nil)

// retryOnFullDisk gives a cancellation write one more try with the reserve freed. A worker that
// filled the volume the database shares must still be cancelable, or nothing can free the space.
func (b *BranchService) retryOnFullDisk(write func() error) error {
	err := write()
	if !db.IsDiskFull(err) {
		return err
	}
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	if releaser, ok := ws.(SpaceReserveReleaser); ok && releaser.ReleaseSpaceReserve() {
		return write()
	}
	return err
}

// settleCanceledRuntime runs on every cancellation path because each one finishes here. On
// failure the job stays cancel-requested, so maintenance retries it and its data stays put.
// needsRetention reports whether the canceled round still has unpublished work that must be
// copied into the recovery folder before the tree can be released.
func (b *BranchService) settleCanceledRuntime(ctx context.Context, jobID string, publish func(), needsRetention func() bool) (workspace.RuntimeSettlement, *recovery.InterruptedWorkingRecord) {
	task, ok, err := b.store.readTask(ctx, jobID)
	if err != nil {
		var damaged bool
		task, damaged, err = jobstate.ReadableTask(task, err)
		if err != nil {
			return workspace.RuntimeSettlement{Err: err}, nil
		}
		ok = damaged
	}
	if !ok || task.Status.IsTerminal() || strings.TrimSpace(task.WorkspaceRoot) == "" {
		return workspace.RuntimeSettlement{}, nil
	}
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	var settlement workspace.RuntimeSettlement
	if settler, ok := ws.(WorkerRuntimeSettler); ok {
		settlement = settler.SettleBranchRuntime(ctx, task.WorkspaceRoot, publish)
		if settlement.Err != nil {
			return settlement, nil
		}
	} else {
		publish()
	}
	if settlement.Err = workspace.RefuseMountedBranch(task.WorkspaceRoot); settlement.Err != nil {
		return settlement, nil
	}
	if needsRetention != nil && !needsRetention() {
		if recorder, ok := ws.(UnkeptSpecialsRecorder); ok && !b.keepWorkspace(ctx, task) {
			if err := recorder.RecordUnkeptSpecials(ctx, jobID, task.WorkspaceRoot); err != nil {
				workerWorkspaceLog.Warn("pipes and sockets of a canceled worker were not recorded", "job_id", jobID, "error", err)
			}
		}
		return settlement, nil
	}
	if retainer, ok := ws.(CanceledWorkRetainer); ok {
		primary := projectroot.RootRef{ID: task.WorkspaceRootID, Path: task.WorkspacePath, IsPrimary: true}
		var retained *recovery.InterruptedWorkingRecord
		retained, settlement.Err = retainer.RetainCanceledWork(ctx, jobID, task.WorkspaceRoot, task.WorkspaceBaselinePath, primary)
		return settlement, retained
	}
	return settlement, nil
}

// retainUnpublishedWork copies unpublished changes from an ended round into the
// recovery folder when checkpoint publication could not hold them.
func (b *BranchService) retainUnpublishedWork(ctx context.Context, task *api.WorkerTask) (*recovery.InterruptedWorkingRecord, error) {
	if task == nil || strings.TrimSpace(task.WorkspaceRoot) == "" {
		return nil, nil
	}
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	retainer, ok := ws.(CanceledWorkRetainer)
	if !ok {
		return nil, nil
	}
	primary := projectroot.RootRef{ID: task.WorkspaceRootID, Path: task.WorkspacePath, IsPrimary: true}
	return retainer.RetainCanceledWork(ctx, task.ID, task.WorkspaceRoot, task.WorkspaceBaselinePath, primary)
}

// retainUnpublishedEnd records where unpublished changes of a failed or stopped
// round live. If the worker still holds its workspace, the folder stays and is
// named; otherwise unpublished bytes are copied to the recovery folder and only
// an actual recovery record marks ChangesInRecoveryFolder.
func (b *BranchService) retainUnpublishedEnd(ctx context.Context, task *api.WorkerTask, kept *keptChanges, retained *recovery.InterruptedWorkingRecord, alreadySettled bool) error {
	if kept.checkpointID != "" || task == nil || strings.TrimSpace(task.WorkspaceRoot) == "" {
		return nil
	}
	if retained != nil {
		kept.recoveryFolder = retained.QuarantineDir
		if kept.changes.Err == nil {
			applyRecoveryRecord(kept, retained)
		}
		return nil
	}
	if kept.unsaved == nil || kept.recoveryFolder != "" {
		return nil
	}
	if b.keepWorkspace(ctx, task) {
		kept.held = true
		kept.inWorkspace = filepath.Base(filepath.Clean(task.WorkspaceRoot))
		return nil
	}
	if alreadySettled {
		// Settling a mounted view moved there what no checkpoint holds.
		if saved, ok := b.recoveredWork(task); ok {
			kept.recovered(saved.Folder, saved.Paths)
		}
		return nil
	}
	rec, err := b.retainUnpublishedWork(ctx, task)
	if err != nil {
		return err
	}
	if rec != nil {
		applyRecoveryRecord(kept, rec)
	}
	return nil
}

// settleFailedMountedRuntime unmounts a failed mounted round after FailJob has
// committed. The committed result then names the recovery folder if settling wrote
// a recovery record, and the writes that settling could not store.
func (b *BranchService) settleFailedMountedRuntime(ctx context.Context, task *api.WorkerTask) error {
	if task == nil || strings.TrimSpace(task.WorkspaceRoot) == "" {
		return nil
	}
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	settler, ok := ws.(WorkerRuntimeSettler)
	if !ok {
		return nil
	}
	settlement := settler.SettleBranchRuntime(ctx, task.WorkspaceRoot, nil)
	if settlement.Err != nil {
		return settlement.Report()
	}
	losses := extractWriteLossDetails(settlement.Report())
	saved, recovered := b.recoveredWork(task)
	if !recovered && len(losses) == 0 {
		return nil
	}
	return b.store.inTx(ctx, func(q *db.Queries, tx *sql.Tx) error {
		amended, err := amendResultTx(ctx, q, task.ID, func(result *api.WorkerResult) bool {
			addWriteLossNotice(result, task, "failed", losses)
			if !recovered {
				return true
			}
			if result.ChangeReport == nil {
				result.ChangeReport = &api.WorkerChangeReport{}
			}
			result.ChangeReport.ChangesInRecoveryFolder = true
			for _, p := range saved.Paths {
				if p != "" && !slices.Contains(result.ChangeReport.ChangedPaths, p) {
					result.ChangeReport.ChangedPaths = append(result.ChangeReport.ChangedPaths, p)
				}
			}
			return true
		})
		if err != nil || !amended {
			return err
		}
		return b.store.emitJobTx(ctx, tx, task.ID)
	})
}

func applyRecoveryRecord(kept *keptChanges, rec *recovery.InterruptedWorkingRecord) {
	paths := make([]string, 0, len(rec.AffectedPaths))
	for _, p := range rec.AffectedPaths {
		paths = append(paths, p.Rel)
	}
	kept.recovered(rec.QuarantineDir, paths)
}

// recovered records that folder, in the recovery folder, holds the round's changes.
func (k *keptChanges) recovered(folder string, paths []string) {
	k.recoveryFolder = folder
	for _, path := range paths {
		if path != "" && !slices.Contains(k.changes.Paths, path) {
			k.changes.Paths = append(k.changes.Paths, path)
		}
	}
}

func (b *BranchService) recoveredWork(task *api.WorkerTask) (workspace.RecoveredWork, bool) {
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	reader, ok := ws.(RecoveredWorkReader)
	if !ok {
		return workspace.RecoveredWork{}, false
	}
	return reader.RecoveredWork(task.WorkspaceRoot, task.ID)
}

func (b *BranchService) mountedRecoveryFolder(task *api.WorkerTask) (string, bool) {
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	reader, ok := ws.(RecoveredWorkReader)
	if !ok {
		return "", false
	}
	return reader.MountedRecoveryFolder(task.WorkspaceRoot, task.ID)
}
