package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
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

// branchDisposal removes worker folders whose work needs them no longer, and
// ends what results say about the changes such a folder held.
type branchDisposal struct {
	store      *SQLStore
	workspaces WorkerWorkspaceManager
}

// releaseBranch gives up a finished job's hold on its folder. empty accepts a
// job that ended without changes.
func (d branchDisposal) releaseBranch(ctx context.Context, id string, empty bool) (bool, error) {
	row, err := d.store.queries.GetWorkerJob(ctx, id)
	if err != nil || row.WorkspaceRelpath.String == "" {
		return false, err
	}
	status := api.WorkerMergeStatus(row.MergeStatus.String)
	if !api.WorkerStatus(row.Status).IsTerminal() || !(disposedResult(status) || empty && (status == api.WorkerMergeStatusAborted || status == "")) {
		return false, fmt.Errorf("worker %s has no bound final result", id)
	}
	return d.releaseFolder(ctx, row, db.ListReferencedWorkerBranchesRow{Folder: row.WorkspaceRelpath.String})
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

// closedWorkerOwner identifies a closed worker's unpublished workspace that must
// be moved into the recovery folder under the exclusive removal lock.
func (d branchDisposal) closedWorkerOwner(ctx context.Context, row db.WorkerJobs, ref db.ListReferencedWorkerBranchesRow, task *api.WorkerTask, round workerrecords.Round, roundFound bool) (*api.WorkerTask, bool, error) {
	if row.ID != "" {
		if !row.ResultJson.Valid || row.ResultJson.String == "" {
			return nil, false, nil
		}
		var result api.WorkerResult
		if err := db.UnmarshalJSON(row.ResultJson, &result); err != nil {
			return nil, false, errors.Join(workspace.ErrBranchRetained, err)
		}
		if result.ChangeReport == nil || result.ChangeReport.ChangesInWorkspace == "" || !roundFound || round.WorkerID == "" {
			return nil, false, nil
		}
		wRow, err := d.store.queries.GetWorker(ctx, round.WorkerID)
		if err != nil {
			return nil, false, errors.Join(workspace.ErrBranchRetained, err)
		}
		if !wRow.ClosedAt.Valid || wRow.ClosedAt.String == "" {
			return nil, false, nil
		}
		return task, true, nil
	}
	if ref.Retired == 0 {
		return nil, false, nil
	}
	wsJobs, err := d.store.queries.ListWorkerJobsWithChangesInWorkspace(ctx, filepath.Base(filepath.Clean(ref.Folder)))
	if err != nil {
		return nil, false, err
	}
	if len(wsJobs) == 0 {
		return nil, false, nil
	}
	// All rounds on a lane share the same workspace root and project root; for
	// baseline-backed folders pick the job that recorded the folder's baseline.
	var owner *api.WorkerTask
	for _, jobID := range wsJobs {
		candidate, ok := d.store.getTask(ctx, jobID)
		if !ok || candidate == nil {
			continue
		}
		if owner == nil {
			owner = candidate
		}
		if candidate.WorkspaceBaselinePath != "" {
			owner = candidate
			break
		}
	}
	if owner == nil {
		return nil, false, workspace.ErrBranchRetained
	}
	owner.WorkspaceRoot = ref.Folder
	return owner, true, nil
}

// Only the final holder needs the disk. The transaction rechecks whether
// another reference remains before committing either kind of release.
func (d branchDisposal) releaseFolder(ctx context.Context, row db.WorkerJobs, ref db.ListReferencedWorkerBranchesRow) (bool, error) {
	refs, err := workerrecords.BranchReferences(ctx, d.store.queries)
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
		read, readErr := d.store.jobs.FromRow(ctx, d.store.db, row)
		task, _, err = jobstate.ReadableTask(read, readErr)
		if err != nil {
			return false, err
		}
		// Without its folder and records nothing can show what would be lost.
		if readErr != nil && task.WorkspaceRoot == "" {
			return false, readErr
		}
	}
	empty := row.ID != "" && !disposedResult(api.WorkerMergeStatus(row.MergeStatus.String))
	var round workerrecords.Round
	var roundFound bool
	if empty {
		round, roundFound, err = workerrecords.New(d.store.db).RoundByJob(ctx, row.ID)
		if err != nil {
			return false, err
		}
	}
	closedOwner, closedWorkspace, err := d.closedWorkerOwner(ctx, row, ref, task, round, roundFound)
	if err != nil {
		return false, err
	}
	var reviewCheckpoint string
	if empty && !closedWorkspace {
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
		if holders > 1 || roundFound {
			ok, err := cleanRound(row, reviewCheckpoint != "")
			if err != nil || !ok {
				return false, errors.Join(workspace.ErrBranchRetained, err)
			}
		}
	}
	commit := func(amendRemoved bool, retainedRec *recovery.InterruptedWorkingRecord) (bool, error) {
		return d.releaseVerifiedBranch(ctx, row, ref, holders == 1, amendRemoved, retainedRec)
	}
	if holders > 1 {
		return commit(false, nil)
	}
	stateRoot, err := d.store.jobs.DataDir()
	if err != nil {
		return false, err
	}
	if task == nil {
		if closedOwner != nil {
			task = closedOwner
		} else {
			task = &api.WorkerTask{WorkerFolders: api.WorkerFolders{WorkspaceStateRoot: stateRoot, WorkspaceRoot: ref.Folder}}
		}
	}
	if d.workspaces == nil {
		return false, &workspace.SettlementError{Err: errors.New("worker workspace manager unavailable")}
	}
	root := task.WorkspaceRoot
	binding := &workspace.Binding{
		Root:                   root,
		ID:                     task.ID,
		SkipMaterializedSettle: closedWorkspace,
	}
	binding.ReleaseReference = func(proof *recovery.WorkingProof) (bool, error) {
		if closedWorkspace {
			retainer, ok := d.workspaces.(CanceledWorkRetainer)
			if !ok {
				return false, workspace.ErrBranchRetained
			}
			primary := projectroot.RootRef{ID: closedOwner.WorkspaceRootID, Path: closedOwner.WorkspacePath, IsPrimary: true}
			rec, rErr := retainer.RetainCanceledWork(ctx, closedOwner.ID, root, closedOwner.WorkspaceBaselinePath, primary)
			if rErr != nil {
				return false, rErr
			}
			if rec != nil {
				binding.RetainedInRecovery = true
				return commit(true, rec)
			}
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
		return commit(closedWorkspace, nil)
	}
	err = d.workspaces.DestroyWorkerWorkspace(ctx, binding)
	return err == nil || isOnlyWriteLoss(err), err
}

func (d branchDisposal) releaseVerifiedBranch(ctx context.Context, row db.WorkerJobs, ref db.ListReferencedWorkerBranchesRow, sole, amendRemoved bool, retainedRec *recovery.InterruptedWorkingRecord) (bool, error) {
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
			if err := d.amendRemovedWorkspaceChangesTx(ctx, tx, ref.Folder, retainedRec); err != nil {
				return err
			}
		}
		if id != "" {
			return d.store.emitReadableJobTx(ctx, tx, id)
		}
		return nil
	}
	err := d.store.inTx(ctx, commit)
	if err == nil && (id != "" || (last && amendRemoved)) {
		d.store.notify()
	}
	return last, err
}

// amendRemovedWorkspaceChangesTx updates results that named workspaceRoot when
// that folder is removed, recording the recovery folder only when rec holds
// preserved bytes.
func (d branchDisposal) amendRemovedWorkspaceChangesTx(ctx context.Context, tx *sql.Tx, workspaceRoot string, rec *recovery.InterruptedWorkingRecord) error {
	name := filepath.Base(filepath.Clean(workspaceRoot))
	q := d.store.queries.WithTx(tx)
	jobs, err := q.ListWorkerJobsWithChangesInWorkspace(ctx, name)
	if err != nil {
		return fmt.Errorf("find results with changes in workspace %s: %w", name, err)
	}
	for _, id := range jobs {
		files := workerFilesIn(d.workspaces, workspaceRoot, id)
		if rec != nil {
			files = workspace.WorkerFiles{Place: workspace.FilesRecovered, Folder: rec.QuarantineDir}
		} else if files.Place != workspace.FilesRecovered {
			files = workspace.WorkerFiles{Place: workspace.FilesGone}
		}
		if _, err := amendResultTx(ctx, q, id, func(result *api.WorkerResult) bool {
			result.ChangeReport.ChangesInWorkspace = ""
			renameUnsaved(d.store.failureCatalog, result, files)
			if rec != nil {
				result.ChangeReport.ChangesInRecoveryFolder = true
				for _, p := range rec.AffectedPaths {
					if p.Rel != "" && !slices.Contains(result.ChangeReport.ChangedPaths, p.Rel) {
						result.ChangeReport.ChangedPaths = append(result.ChangeReport.ChangedPaths, p.Rel)
					}
				}
			}
			return true
		}); err != nil {
			return err
		}
		if err := d.store.releaseReservationsTx(ctx, tx, id); err != nil {
			return err
		}
		if err := d.store.emitReadableJobTx(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// ReleaseDisposedBranches finishes interrupted cleanups, including jobs
// written before rejection released later rounds and orphaned children.
func (b *BranchService) ReleaseDisposedBranches(ctx context.Context) (int, error) {
	refs, err := workerrecords.BranchReferences(ctx, b.store.queries)
	if err != nil {
		return 0, err
	}
	disposal := branchDisposal{store: b.store, workspaces: b.workspaces()}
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
			if gone && isOnlyWriteLoss(err) {
				workerWorkspaceLog.Warn("worker folder removed with lost writes", "holder", id, "error", err)
			} else {
				workerWorkspaceLog.Warn("keeping worker folder", "holder", id, "error", err)
			}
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
		gone, err := disposal.releaseBranch(ctx, row.ID, empty)
		record(gone, err, row.ID)
	}
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return removed, errors.Join(append(blocked, err)...)
		}
		if ref.Retired != 0 {
			gone, err := disposal.releaseFolder(ctx, db.WorkerJobs{}, ref)
			record(gone, err, ref.LaneWorker)
		}
	}
	return removed, errors.Join(append(blocked, ctx.Err())...)
}
