package worker

import (
	"context"
	"database/sql"
	"fmt"
	"os"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func disposedResult(status api.WorkerMergeStatus) bool {
	return status == api.WorkerMergeStatusMerged || status == api.WorkerMergeStatusRejected || status == api.WorkerMergeStatusOrphaned
}

// A disposition covers the recorded work only. In particular an aborted
// round may still hold bytes that could not be read at settlement.
func verifyDisposedTree(ctx context.Context, task *api.WorkerTask) error {
	meta, err := workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot))
	if err != nil {
		return err
	}
	if meta.PreparationKind == adapter.PreparationMounted {
		// The mount contains no working copy. The runtime settler must
		// still salvage its backing and prove the mount is gone.
		return nil
	}
	var proven map[workspacebaseline.ProvenFile]bool
	if meta.LastPublishedCheckpointID != "" && task.WorkspaceOverlayPath == "" {
		_, manifest, present, err := session.OpenTaskCheckpointStore(ctx, task, meta.LastPublishedCheckpointID)
		if err != nil {
			return err
		}
		if !present {
			return fmt.Errorf("missing checkpoint for worker %s", task.ID)
		}
		proven = make(map[workspacebaseline.ProvenFile]bool, len(manifest.Entries))
		for _, entry := range manifest.Entries {
			if entry.Deleted {
				continue
			}
			body := entry.Final.SHA256
			if entry.Final.Mode&os.ModeSymlink != 0 {
				body = entry.Final.LinkTarget
			}
			proven[workspacebaseline.ProvenFile{
				RootID: entry.Path.RootID, Rel: entry.Path.Rel, Mode: entry.Final.Mode, Body: body,
			}] = true
		}
	}
	roots, err := workspace.LoadBranchRoots(task.WorkspaceRoot)
	if err != nil {
		return err
	}
	return workspacebaseline.VerifyDisposal(ctx, roots, task.WorkspaceRoot, workspacebaseline.DisposalProof{
		Baseline: task.WorkspaceBaselinePath, Overlay: task.WorkspaceOverlayPath,
		Landed: task.MergeStatus == api.WorkerMergeStatusMerged, Checkpoint: proven,
	})
}

func verifyEmptyBranch(ctx context.Context, task *api.WorkerTask) error {
	changes := inspectRound(ctx, task)
	if changes.Err != nil {
		return changes.Err
	}
	if len(changes.Paths) != 0 {
		return workspace.ErrBranchRetained
	}
	roots, err := workspace.LoadBranchRoots(task.WorkspaceRoot)
	if err != nil {
		return err
	}
	return workspacebaseline.VerifyDisposal(ctx, roots, task.WorkspaceRoot, workspacebaseline.DisposalProof{
		Baseline: task.WorkspaceBaselinePath,
	})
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
	finished := disposedResult(task.MergeStatus) || empty && task.MergeStatus == api.WorkerMergeStatusAborted
	if task.WorkspaceRoot == "" || !task.Status.IsTerminal() || !finished {
		return fmt.Errorf("worker %s has no bound final result", id)
	}
	return workspace.WithExclusiveBranch(task.WorkspaceRoot, func() error {
		if empty {
			if err := verifyEmptyBranch(ctx, task); err != nil {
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
		if ref.Retired != 0 {
			if err := b.store.releaseRetiredPreparation(ctx, ref); err != nil {
				workerWorkspaceLog.Warn("keeping retired worker folder", "worker_id", ref.LaneWorker, "error", err)
			}
		}
	}
	rows, err := b.store.queries.ListWorkerJobsForBranchRetention(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		status := api.WorkerMergeStatus(row.MergeStatus.String)
		empty := status == api.WorkerMergeStatusAborted
		if empty {
			task, found, err := b.store.readTask(ctx, row.ID)
			if err != nil {
				return err
			}
			if !found || b.keepWorkspace(ctx, task) {
				continue
			}
		} else if !disposedResult(status) {
			continue
		}
		if err := b.store.releaseBranch(ctx, row.ID, empty, nil); err != nil {
			workerWorkspaceLog.Warn("keeping worker folder", "job_id", row.ID, "error", err)
		}
	}
	return ctx.Err()
}
