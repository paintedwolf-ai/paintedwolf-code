package worker

import (
	"context"
	"database/sql"
	"os"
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
	RetainHeldCanceledWork(ctx context.Context, held workspace.HeldFolder, jobID, baselinePath string, primary projectroot.RootRef) (*recovery.InterruptedWorkingRecord, error)
}

// UnkeptSpecialsRecorder names what no checkpoint can hold of a canceled worker's saved work.
type UnkeptSpecialsRecorder interface {
	RecordUnkeptSpecials(ctx context.Context, jobID, root string) error
}

// WorkerFilesReader says where a round's files are now.
type WorkerFilesReader interface {
	WorkerFiles(root, jobID string) workspace.WorkerFiles
}

var _ CanceledWorkRetainer = (*workspace.Manager)(nil)
var _ UnkeptSpecialsRecorder = (*workspace.Manager)(nil)
var _ WorkerFilesReader = (*workspace.Manager)(nil)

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
		kept.recovered(workspace.RecoveredFiles(*retained))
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
		if saved := b.workerFiles(task); saved.Place == workspace.FilesRecovered {
			kept.recovered(saved)
		}
		return nil
	}
	rec, err := b.retainUnpublishedWork(ctx, task)
	if err != nil {
		return err
	}
	if rec != nil {
		kept.recovered(workspace.RecoveredFiles(*rec))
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
	saved := b.workerFiles(task)
	recovered := saved.Place == workspace.FilesRecovered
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
			addRecovered(result.ChangeReport, saved)
			renameUnsaved(b.store.failureCatalog, result, saved)
			return true
		})
		if err != nil || !amended {
			return err
		}
		return b.store.emitJobTx(ctx, tx, task.ID)
	})
}

// recovered records that the recovery folder holds the round's changes. It adds what is known to have
// changed, and never settles a survey that failed.
func (k *keptChanges) recovered(saved workspace.WorkerFiles) {
	k.recoveryFolder = saved.Folder
	k.changes.observed = true
	k.changes.partial = k.changes.partial || saved.Partial
	k.changes.Paths = addPaths(k.changes.Paths, saved.Paths)
}

// addRecovered does to a stored report what recovered does before one is stored.
func addRecovered(report *api.WorkerChangeReport, saved workspace.WorkerFiles) {
	report.ChangesInRecoveryFolder = true
	report.ChangedPaths = addPaths(report.ChangedPaths, saved.Paths)
	if saved.Partial {
		markUnread(report)
	}
}

func addPaths(paths, more []string) []string {
	for _, path := range more {
		if path != "" && !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	return paths
}

// workerFiles says where the files of the task's round are now. Whatever names their place asks it.
func (b *BranchService) workerFiles(task *api.WorkerTask) workspace.WorkerFiles {
	return workerFilesIn(b.workspaces(), task.WorkspaceRoot, task.ID)
}

func workerFilesIn(workspaces WorkerWorkspaceManager, root, jobID string) workspace.WorkerFiles {
	if reader, ok := workspaces.(WorkerFilesReader); ok {
		return reader.WorkerFiles(root, jobID)
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return workspace.WorkerFiles{Place: workspace.FilesGone}
	}
	return workspace.WorkerFiles{Place: workspace.FilesInFolder, Folder: root}
}
