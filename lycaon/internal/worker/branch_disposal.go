package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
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
func verifyDisposedTree(ctx context.Context, task *api.WorkerTask, proof *recovery.WorkingProof) error {
	meta, err := workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot))
	if err != nil {
		return err
	}
	use := workspace.ReleaseSavedBranch
	if task.MergeStatus == api.WorkerMergeStatusMerged {
		use = workspace.ReleaseLandedBranch
	}
	evidence := workspace.BranchEvidence{Storage: proof, Baseline: task.WorkspaceBaselinePath, Overlay: task.WorkspaceOverlayPath}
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

// releaseBranch keeps the folder locked through runtime settlement, proof,
// the final reference decision and removal. An aborted job can mean a failed save.
func (s *SQLStore) releaseBranch(ctx context.Context, id string, empty bool, manager WorkerWorkspaceManager) (bool, error) {
	row, err := s.queries.GetWorkerJob(ctx, id)
	if err != nil || row.WorkspaceRelpath.String == "" {
		return false, err
	}
	task, err := s.jobs.FromRow(ctx, s.db, row)
	if err != nil {
		return false, err
	}
	review := task.MergeStatus == "" && task.ReviewOf != "" && task.Scope != nil && task.Scope.Mode == api.TaskScopeModeRead
	finished := disposedResult(task.MergeStatus) || empty && (task.MergeStatus == api.WorkerMergeStatusAborted || review)
	if task.WorkspaceRoot == "" || !task.Status.IsTerminal() || !finished {
		return false, fmt.Errorf("worker %s has no bound final result", id)
	}
	return s.releaseFolder(ctx, manager, task, row, db.ListReferencedWorkerBranchesRow{Folder: row.WorkspaceRelpath.String}, empty)
}

// A retired preparation may outlive its last job. Both references use
// the same settlement, and the transaction checks the owner count again.
func (s *SQLStore) releaseFolder(ctx context.Context, manager WorkerWorkspaceManager, task *api.WorkerTask, row db.WorkerJobs, ref db.ListReferencedWorkerBranchesRow, empty bool) (bool, error) {
	root := task.WorkspaceRoot
	removed := false
	err := workspace.WithExclusiveBranch(root, func() error {
		refs, err := workerrecords.BranchReferences(ctx, s.queries)
		if err != nil {
			return err
		}
		holders := 0
		for _, other := range refs {
			if filepath.Base(other.Folder) == filepath.Base(root) {
				holders++
			}
		}
		if holders == 0 {
			return fmt.Errorf("worker folder %s has no owner", root)
		}
		release := func(proof *recovery.WorkingProof) (bool, error) {
			return s.releaseVerifiedBranch(ctx, task, row, ref, empty, holders == 1, proof)
		}
		if holders > 1 {
			_, err := release(nil)
			return err
		}
		if manager == nil {
			return &workspace.SettlementError{Err: errors.New("worker workspace manager unavailable")}
		}
		err = manager.DestroyWorkerWorkspace(ctx, &workspace.Binding{Root: root, ID: task.ID, ReleaseReference: release})
		removed = err == nil
		return err
	})
	return removed, err
}

func (s *SQLStore) releaseVerifiedBranch(ctx context.Context, task *api.WorkerTask, row db.WorkerJobs, ref db.ListReferencedWorkerBranchesRow, empty, sole bool, proof *recovery.WorkingProof) (bool, error) {
	id := task.ID
	if empty {
		if projectDisconnected(task.WorkspaceRoot) {
			return false, workspace.ErrBranchRetained
		}
		if _, err := workspace.InspectBranch(ctx, task.WorkspaceRoot, workspace.ReleaseEmptyBranch, workspace.BranchEvidence{Storage: proof, Baseline: task.WorkspaceBaselinePath}); err != nil {
			return false, err
		}
	} else if sole {
		// A shared folder remains in use. Only its last owner can
		// disconnect the view and prove its storage disposable.
		if err := verifyDisposedTree(ctx, task, proof); err != nil {
			return false, err
		}
	}
	var last bool
	commit := func(q *db.Queries) error {
		if id != "" {
			current, err := q.GetWorkerJob(ctx, id)
			if err != nil {
				return err
			}
			if current.Status != row.Status || current.MergeStatus != row.MergeStatus ||
				current.WorkspaceRelpath != row.WorkspaceRelpath || current.WorkspaceBaselineID != row.WorkspaceBaselineID ||
				current.WorkspaceOverlayID != row.WorkspaceOverlayID {
				return fmt.Errorf("worker %s changed during branch release", id)
			}
		}
		var err error
		last, err = workerrecords.ReleaseBranchReference(ctx, q, ref, id)
		if err == nil && last != sole {
			return fmt.Errorf("worker %s folder owners changed during release", id)
		}
		return err
	}
	if id == "" {
		err := s.inTx(ctx, func(q *db.Queries, _ *sql.Tx) error { return commit(q) })
		return last, err
	}
	err := s.mutateInTx(ctx, id, commit)
	return last, err
}

// ReleaseDisposedBranches finishes interrupted cleanups, including jobs
// written before rejection released later rounds and orphaned children.
func (b *BranchService) ReleaseDisposedBranches(ctx context.Context) (int, error) {
	refs, err := workerrecords.BranchReferences(ctx, b.store.queries)
	if err != nil {
		return 0, err
	}
	b.mu.Lock()
	manager := b.workerWorkspace
	b.mu.Unlock()
	var blocked []error
	removed := 0
	record := func(gone bool, err error, id string) {
		if gone {
			removed++
		}
		if err != nil {
			var runtime *workspace.SettlementError
			if errors.As(err, &runtime) {
				blocked = append(blocked, err)
			}
			workerWorkspaceLog.Warn("keeping worker folder", "owner", id, "error", err)
		}
	}
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return removed, errors.Join(append(blocked, err)...)
		}
		if ref.Retired != 0 {
			task := &api.WorkerTask{WorkspaceRoot: ref.Folder}
			gone, err := b.store.releaseFolder(ctx, manager, task, db.WorkerJobs{}, ref, false)
			record(gone, err, ref.LaneWorker)
		}
	}
	rows, err := b.store.queries.ListWorkerJobsForBranchRetention(ctx)
	if err != nil {
		return removed, errors.Join(append(blocked, err)...)
	}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return removed, errors.Join(append(blocked, err)...)
		}
		status := api.WorkerMergeStatus(row.MergeStatus.String)
		if !api.WorkerStatus(row.Status).IsTerminal() {
			continue
		}
		empty := status == api.WorkerMergeStatusAborted || status == ""
		if !empty && !disposedResult(status) {
			continue
		}
		gone, err := b.store.releaseBranch(ctx, row.ID, empty, manager)
		record(gone, err, row.ID)
	}
	return removed, errors.Join(append(blocked, ctx.Err())...)
}
