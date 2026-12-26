package worker

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func disposedResult(status api.WorkerMergeStatus) bool {
	return status == api.WorkerMergeStatusMerged || status == api.WorkerMergeStatusRejected || status == api.WorkerMergeStatusOrphaned
}

// A disposition covers the recorded work only. Surviving files may
// include a later edit that was never published.
func verifyDisposedTree(ctx context.Context, task *api.WorkerTask) error {
	meta, err := workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot))
	if err != nil {
		return err
	}
	use := workspace.ReleaseSavedBranch
	if task.MergeStatus == api.WorkerMergeStatusMerged {
		use = workspace.ReleaseLandedBranch
	}
	evidence := workspace.BranchEvidence{Baseline: task.WorkspaceBaselinePath, Overlay: task.WorkspaceOverlayPath}
	if meta.LastPublishedCheckpointID != "" && evidence.Overlay == "" {
		_, manifest, present, err := session.OpenTaskCheckpointStore(ctx, task, meta.LastPublishedCheckpointID)
		if err != nil {
			return err
		}
		if !present {
			return fmt.Errorf("missing checkpoint for worker %s", task.ID)
		}
		evidence.Checkpoint = &manifest
	}
	_, err = workspace.InspectBranch(ctx, task.WorkspaceRoot, use, evidence)
	return err
}

func removeWorkerFolder(ctx context.Context, manager WorkerWorkspaceManager, jobID string) func(string) error {
	if manager == nil {
		return nil
	}
	return func(root string) error {
		if err := session.ClearWorkspaceCheckpointMarkForRoot(root); err != nil {
			return err
		}
		return manager.DestroyWorkerWorkspace(ctx, &workspace.Binding{ID: jobID, Root: root})
	}
}

// ReleaseDisposedBranch keeps the tree locked through verification, the last
// reference decision and removal. Startup sweeps finish interrupted removals.
func (s *SQLStore) ReleaseDisposedBranch(ctx context.Context, id string, remove func(string) error) error {
	return s.releaseBranch(ctx, id, false, remove)
}

// An aborted job can also mean a failed save. Its status never proves emptiness.
func (s *SQLStore) releaseBranch(ctx context.Context, id string, empty bool, remove func(string) error) error {
	row, err := s.queries.GetWorkerJob(ctx, id)
	if err != nil || row.WorkspaceRelpath.String == "" {
		return err
	}
	task, err := s.jobs.FromRow(ctx, s.db, row)
	if err != nil {
		return err
	}
	review := task.MergeStatus == "" && task.ReviewOf != "" && task.Scope != nil && task.Scope.Mode == api.TaskScopeModeRead
	finished := disposedResult(task.MergeStatus) || empty && (task.MergeStatus == api.WorkerMergeStatusAborted || review)
	if task.WorkspaceRoot == "" || !task.Status.IsTerminal() || !finished {
		return fmt.Errorf("worker %s has no bound final result", id)
	}
	return workspace.WithExclusiveBranch(task.WorkspaceRoot, func() error {
		if empty {
			if projectDisconnected(task.WorkspaceRoot) {
				return workspace.ErrBranchRetained
			}
			if _, err := workspace.InspectBranch(ctx, task.WorkspaceRoot, workspace.ReleaseEmptyBranch, workspace.BranchEvidence{Baseline: task.WorkspaceBaselinePath}); err != nil {
				return err
			}
		} else if err := verifyDisposedTree(ctx, task); err != nil {
			return err
		}
		var last bool
		err := s.mutateInTx(ctx, id, func(q *db.Queries) error {
			current, err := q.GetWorkerJob(ctx, id)
			if err != nil {
				return err
			}
			if current.Status != row.Status || current.MergeStatus != row.MergeStatus ||
				current.WorkspaceRelpath != row.WorkspaceRelpath || current.WorkspaceBaselineID != row.WorkspaceBaselineID ||
				current.WorkspaceOverlayID != row.WorkspaceOverlayID {
				return fmt.Errorf("worker %s changed during branch release", id)
			}
			ref := db.ListReferencedWorkerBranchesRow{Folder: row.WorkspaceRelpath.String}
			last, err = workerrecords.ReleaseBranchReference(ctx, q, ref, id)
			return err
		})
		if err != nil || !last || remove == nil {
			return err
		}
		return remove(task.WorkspaceRoot)
	})
}

func (s *SQLStore) releaseRetiredPreparation(ctx context.Context, ref db.ListReferencedWorkerBranchesRow) error {
	return workspace.WithExclusiveBranch(ref.Folder, func() error {
		if err := verifyDisposedTree(ctx, &api.WorkerTask{WorkspaceRoot: ref.Folder}); err != nil {
			return err
		}
		return s.inTx(ctx, func(q *db.Queries, _ *sql.Tx) error {
			_, err := workerrecords.ReleaseBranchReference(ctx, q, ref, "")
			return err
		})
	})
}

// ReleaseDisposedBranches finishes interrupted cleanups, including jobs
// written before rejection released later rounds and orphaned children.
func (b *BranchService) ReleaseDisposedBranches(ctx context.Context) error {
	refs, err := workerrecords.BranchReferences(ctx, b.store.queries)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ref.Retired != 0 {
			if err := b.store.releaseRetiredPreparation(ctx, ref); err != nil {
				workerWorkspaceLog.Warn("keeping retired worker folder", "worker_id", ref.LaneWorker, "error", err)
			}
		}
	}
	b.mu.Lock()
	manager := b.workerWorkspace
	b.mu.Unlock()
	rows, err := b.store.queries.ListWorkerJobsForBranchRetention(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		status := api.WorkerMergeStatus(row.MergeStatus.String)
		if !api.WorkerStatus(row.Status).IsTerminal() {
			continue
		}
		empty := status == api.WorkerMergeStatusAborted || status == ""
		if !empty && !disposedResult(status) {
			continue
		}
		if err := b.store.releaseBranch(ctx, row.ID, empty, removeWorkerFolder(ctx, manager, row.ID)); err != nil {
			workerWorkspaceLog.Warn("keeping worker folder", "job_id", row.ID, "error", err)
		}
	}
	return ctx.Err()
}
