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
	"github.com/lycaon/lycaon/internal/projectroot"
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
	evidence := workspace.BranchEvidence{StateRoot: task.WorkspaceStateRoot, Storage: proof, Baseline: task.WorkspaceBaselinePath, Overlay: task.WorkspaceOverlayPath}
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

func (s *SQLStore) releaseBranch(ctx context.Context, id string, empty bool, manager WorkerWorkspaceManager) (bool, error) {
	return s.releaseBranchMode(ctx, id, empty, false, manager)
}

func (s *SQLStore) releaseBranchMode(ctx context.Context, id string, empty, allowRecovered bool, manager WorkerWorkspaceManager) (bool, error) {
	row, err := s.queries.GetWorkerJob(ctx, id)
	if err != nil || row.WorkspaceRelpath.String == "" {
		return false, err
	}
	status := api.WorkerMergeStatus(row.MergeStatus.String)
	if !api.WorkerStatus(row.Status).IsTerminal() || !(disposedResult(status) || empty && (status == api.WorkerMergeStatusAborted || status == "")) {
		return false, fmt.Errorf("worker %s has no bound final result", id)
	}
	return s.releaseFolder(ctx, manager, row, db.ListReferencedWorkerBranchesRow{Folder: row.WorkspaceRelpath.String}, allowRecovered)
}

// A successful read-only review has no write survey. For a writer,
// even an aborted round may have failed to save.
func cleanRound(row db.WorkerJobs, review bool) (bool, error) {
	if api.WorkerStatus(row.Status) != api.WorkerStatusComplete {
		return false, nil
	}
	var result api.WorkerResult
	if err := db.UnmarshalJSON(row.ResultJson, &result); err != nil {
		return false, err
	}
	if status, ok := result.DeclaredStatus(); !ok || status != api.WorkerSummaryStatusComplete {
		return false, nil
	}
	// Decoding alone silently discards duplicate, null and unknown fields.
	// Only a lossless read of the host-written result can authorize release.
	stored, err := db.MarshalJSON(result)
	if err != nil || stored != row.ResultJson {
		return false, err
	}
	r := result.ChangeReport
	if r == nil {
		return review, nil
	}
	return !r.WorkspaceDirty && len(r.ChangedPaths) == 0 &&
		len(r.DiffStat) == 0 && (r.Changed == nil || r.Changed.Empty()), nil
}

// Only the final holder needs the disk. The transaction rechecks whether
// another reference remains before committing either kind of release.
func (s *SQLStore) releaseFolder(ctx context.Context, manager WorkerWorkspaceManager, row db.WorkerJobs, ref db.ListReferencedWorkerBranchesRow, allowRecovered bool) (bool, error) {
	refs, err := workerrecords.BranchReferences(ctx, s.queries)
	if err != nil {
		return false, err
	}
	holders := 0
	for _, other := range refs {
		if filepath.Base(other.Folder) == filepath.Base(ref.Folder) {
			holders++
		}
	}
	if holders == 0 {
		return false, fmt.Errorf("worker folder %s has no holder", ref.Folder)
	}
	var task *api.WorkerTask
	if row.ID != "" {
		task, err = s.jobs.FromRow(ctx, s.db, row)
		if err != nil {
			return false, err
		}
	}
	empty := row.ID != "" && !disposedResult(api.WorkerMergeStatus(row.MergeStatus.String))
	recoveredForRelease := false
	var retainedRec *recovery.InterruptedWorkingRecord
	var amendRemovedWorkspace bool
	var reviewCheckpoint string
	if empty {
		round, found, err := workerrecords.New(s.db).RoundByJob(ctx, row.ID)
		if err != nil {
			return false, err
		}
		var result api.WorkerResult
		_ = db.UnmarshalJSON(row.ResultJson, &result)
		inRecovery := result.ChangeReport != nil && result.ChangeReport.ChangesInRecoveryFolder
		closedWorkspace := false
		if result.ChangeReport != nil && result.ChangeReport.ChangesInWorkspace != "" && found && round.WorkerID != "" {
			if wRow, wErr := s.queries.GetWorker(ctx, round.WorkerID); wErr == nil && wRow.ClosedAt.Valid && wRow.ClosedAt.String != "" {
				closedWorkspace = true
			}
		}
		if allowRecovered && (inRecovery || closedWorkspace) {
			if holders == 1 && closedWorkspace && !inRecovery {
				if retainer, ok := manager.(CanceledWorkRetainer); ok && task != nil && task.WorkspaceRoot != "" {
					primary := projectroot.RootRef{ID: task.WorkspaceRootID, Path: task.WorkspacePath, IsPrimary: true}
					rec, rErr := retainer.RetainCanceledWork(ctx, row.ID, task.WorkspaceRoot, task.WorkspaceBaselinePath, primary)
					if rErr != nil {
						return false, rErr
					}
					retainedRec = rec
				}
			}
			if holders > 1 || inRecovery || retainedRec != nil {
				recoveredForRelease = true
				amendRemovedWorkspace = closedWorkspace
			} else if reader, ok := manager.(RecoveredWorkReader); ok {
				if _, ok := reader.RecoveredWorkPaths(row.ID); ok {
					recoveredForRelease = true
					amendRemovedWorkspace = closedWorkspace
				} else {
					return false, workspace.ErrBranchRetained
				}
			} else {
				return false, workspace.ErrBranchRetained
			}
		} else {
			if row.MergeStatus.String == "" {
				// A review reads its sealed subject (no write survey). An isolated
				// read-only job has no merge status and is released only after a
				// lossless clean-round survey confirms no files changed.
				switch workerrecords.WorkspaceKindOf(task) {
				case api.WorkerWorkspaceKindReviewedState:
					subject, review, err := round.Subject()
					if err != nil || !review {
						return false, workspace.ErrBranchRetained
					}
					reviewCheckpoint = subject.CheckpointID
				case api.WorkerWorkspaceKindOwnFolder:
					if task.EffectiveScope().IsWrite() {
						return false, workspace.ErrBranchRetained
					}
					ok, err := cleanRound(row, false)
					if err != nil || !ok {
						return false, errors.Join(workspace.ErrBranchRetained, err)
					}
				default:
					return false, workspace.ErrBranchRetained
				}
			}
			if holders > 1 || found {
				ok, err := cleanRound(row, reviewCheckpoint != "")
				if err != nil || !ok {
					return false, errors.Join(workspace.ErrBranchRetained, err)
				}
			}
		}
	}
	if row.ID == "" && ref.Retired != 0 && holders == 1 {
		// A closed worker's retired lane may still be named by an unpublished round's
		// ChangeReport; preserve its bytes in the recovery folder before removing it.
		wsJobs, wsErr := s.queries.ListWorkerJobsWithChangesInWorkspace(ctx, filepath.Base(filepath.Clean(ref.Folder)))
		if wsErr != nil {
			return false, wsErr
		}
		if len(wsJobs) > 0 {
			ownerTask, ok := s.getTask(ctx, wsJobs[0])
			if ok && ownerTask != nil {
				ownerTask.WorkspaceRoot = ref.Folder
				if retainer, ok := manager.(CanceledWorkRetainer); ok {
					primary := projectroot.RootRef{ID: ownerTask.WorkspaceRootID, Path: ownerTask.WorkspacePath, IsPrimary: true}
					rec, rErr := retainer.RetainCanceledWork(ctx, ownerTask.ID, ref.Folder, ownerTask.WorkspaceBaselinePath, primary)
					if rErr != nil {
						return false, rErr
					}
					retainedRec = rec
				}
				hasRecovery := retainedRec != nil
				if !hasRecovery {
					if reader, ok := manager.(RecoveredWorkReader); ok {
						_, hasRecovery = reader.RecoveredWorkPaths(ownerTask.ID)
					}
				}
				if !hasRecovery {
					return false, workspace.ErrBranchRetained
				}
				task = ownerTask
				recoveredForRelease = true
				amendRemovedWorkspace = true
			}
		}
	}
	commit := func() (bool, error) {
		return s.releaseVerifiedBranch(ctx, row, ref, holders == 1, amendRemovedWorkspace, retainedRec)
	}
	if holders > 1 {
		return commit()
	}
	stateRoot, err := s.jobs.DataDir()
	if err != nil {
		return false, err
	}
	if task == nil {
		task = &api.WorkerTask{WorkerFolders: api.WorkerFolders{WorkspaceStateRoot: stateRoot, WorkspaceRoot: ref.Folder}}
	}
	if manager == nil {
		return false, &workspace.SettlementError{Err: errors.New("worker workspace manager unavailable")}
	}
	root := task.WorkspaceRoot
	release := func(proof *recovery.WorkingProof) (bool, error) {
		if recoveredForRelease {
			return commit()
		}
		if empty {
			if projectDisconnected(root) {
				return false, workspace.ErrBranchRetained
			}
			if _, err := workspace.InspectBranch(ctx, root, workspace.ReleaseEmptyBranch, workspace.BranchEvidence{StateRoot: task.WorkspaceStateRoot, Storage: proof, Baseline: task.WorkspaceBaselinePath, ReviewCheckpoint: reviewCheckpoint}); err != nil {
				return false, err
			}
		} else if err := verifyDisposedTree(ctx, task, proof); err != nil {
			return false, err
		}
		return commit()
	}
	err = manager.DestroyWorkerWorkspace(ctx, &workspace.Binding{
		Root: root, ID: task.ID, ReleaseReference: release, RetainedInRecovery: recoveredForRelease,
	})
	return err == nil, err
}

func (s *SQLStore) releaseVerifiedBranch(ctx context.Context, row db.WorkerJobs, ref db.ListReferencedWorkerBranchesRow, sole, amendRemoved bool, retainedRec *recovery.InterruptedWorkingRecord) (bool, error) {
	id := row.ID
	var last bool
	commit := func(q *db.Queries, tx *sql.Tx) error {
		if id != "" {
			current, err := q.GetWorkerJob(ctx, id)
			if err != nil {
				return err
			}
			if current.Status != row.Status || current.MergeStatus != row.MergeStatus ||
				current.ResultJson != row.ResultJson || current.ScopeJson != row.ScopeJson ||
				current.WorkspaceRelpath != row.WorkspaceRelpath || current.WorkspaceBaselineID != row.WorkspaceBaselineID ||
				current.WorkspaceOverlayID != row.WorkspaceOverlayID {
				return fmt.Errorf("worker %s changed during branch release", id)
			}
		}
		var err error
		last, err = workerrecords.ReleaseBranchReference(ctx, q, ref, id)
		if err == nil && last != sole {
			return fmt.Errorf("worker %s folder holders changed during release", id)
		}
		if err != nil {
			return err
		}
		if last && amendRemoved {
			if err := s.amendRemovedWorkspaceChangesTx(ctx, tx, ref.Folder, retainedRec); err != nil {
				return err
			}
		}
		if id != "" {
			return s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, id)
		}
		return nil
	}
	err := s.inTx(ctx, commit)
	if err == nil && (id != "" || (last && amendRemoved)) {
		s.notify()
	}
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
			workerWorkspaceLog.Warn("keeping worker folder", "holder", id, "error", err)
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
		gone, err := b.store.releaseBranchMode(ctx, row.ID, empty, true, manager)
		record(gone, err, row.ID)
	}
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return removed, errors.Join(append(blocked, err)...)
		}
		if ref.Retired != 0 {
			gone, err := b.store.releaseFolder(ctx, manager, db.WorkerJobs{}, ref, true)
			record(gone, err, ref.LaneWorker)
		}
	}
	return removed, errors.Join(append(blocked, ctx.Err())...)
}
