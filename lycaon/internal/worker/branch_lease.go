package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// ErrWorkerBranchUnavailable reports a branch tree that could not be leased.
// Callers can inspect the wrapped cause with errors.Is:
//   - ErrWorkerBranchCleared: tree absent on disk, recoverable via Restore.
//   - ErrWorkerBranchGone: tree absent on disk and not recoverable.
//   - workspace.ErrBranchVolumeUnavailable: backing volume is absent.
var (
	ErrWorkerBranchUnavailable = errors.New("worker branch is unavailable")
	ErrWorkerBranchCleared     = errors.New("worker branch tree is cleared")
	ErrWorkerBranchGone        = errors.New("worker branch tree is gone")
	// ErrWorkerBranchUnread leaves it unknown whether the job or its branch tree exists.
	ErrWorkerBranchUnread = errors.New("worker branch could not be read")
)

// BranchLeaseOptions controls side effects when leasing an existing branch.
// Human callers pass Touch: false so browsing never renews retention last-use.
type BranchLeaseOptions struct {
	Touch bool
}

// BranchEnsureReport summarizes what EnsureWorkerBranch did to produce the tree.
type BranchEnsureReport struct {
	Rebuilt     bool
	Materialize workspacebaseline.MaterializeReport
}

// BranchRecoverable reports whether task meets ensureWorkerBranch's recovery
// preconditions: a retained published checkpoint or a recorded
// WorkspaceOverlayPath. It never reads BranchJob.Sealed.
func BranchRecoverable(task *api.WorkerTask) bool {
	if task == nil || !task.EffectiveScope().IsWrite() {
		return false
	}
	root := strings.TrimSpace(task.WorkspaceRoot)
	if root == "" {
		return false
	}
	if strings.TrimSpace(task.WorkspaceOverlayPath) != "" {
		return true
	}
	_, _, ok := workspace.BranchCheckpoint(root)
	return ok
}

// BranchLease is a held worker branch. While it is held the tree stays on
// disk; retention steps aside. Release it when the read is over.
type BranchLease struct {
	Root    string
	release func()
}

// Release ends the lease. It is safe to call more than once.
func (l *BranchLease) Release() {
	if l == nil || l.release == nil {
		return
	}
	l.release()
	l.release = nil
}

// CheckpointBranchRebuilder reconstructs a tree from its retained checkpoint, and reports false
// when no checkpoint applies. The branch is named by its job, or by the lane it is.
type CheckpointBranchRebuilder interface {
	RebuildRecoveredBranch(ctx context.Context, root, branch string) (bool, error)
}

// EvictBranch applies the workspace recovery rules before reclaiming a sealed tree.
func (b *BranchService) EvictBranch(ctx context.Context, branchRoot string) error {
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	if evictor, ok := ws.(interface {
		EvictWorkerBranch(context.Context, string) error
	}); ok {
		if err := session.ClearWorkspaceCheckpointMarkForRoot(branchRoot); err != nil {
			return err
		}
		return evictor.EvictWorkerBranch(ctx, branchRoot)
	}
	return fmt.Errorf("worker workspace eviction unavailable")
}

// WorkerBranches materializes a job's branch tree on demand. A tree that
// retention reclaimed is rebuilt from the job's baseline and overlay records
// before the lease is handed back, so callers never see an evicted branch.
type WorkerBranches interface {
	EnsureWorkerBranch(ctx context.Context, jobID string) (*api.WorkerTask, *BranchLease, BranchEnsureReport, error)
}

// ensureWorkerBranch rebuilds the tree while holding its lease.
func ensureWorkerBranch(ctx context.Context, task *api.WorkerTask, ws WorkerWorkspaceManager) (*BranchLease, BranchEnsureReport, error) {
	if task == nil || !task.EffectiveScope().IsWrite() {
		return nil, BranchEnsureReport{}, fmt.Errorf("%w: %s is not a write worker: %w", ErrWorkerBranchUnavailable, taskIDOrBlank(task), ErrWorkerBranchGone)
	}
	return ensureBranchTree(ctx, task, ws)
}

// ensureBranchTree also serves a reviewer, whose view of its subject can be lost like any other.
func ensureBranchTree(ctx context.Context, task *api.WorkerTask, ws WorkerWorkspaceManager) (*BranchLease, BranchEnsureReport, error) {
	root := strings.TrimSpace(task.WorkspaceRoot)
	if root == "" {
		return nil, BranchEnsureReport{}, fmt.Errorf("%w: %s has no branch: %w", ErrWorkerBranchUnavailable, task.ID, ErrWorkerBranchGone)
	}
	release, err := workspace.AcquireBranchUse(ctx, root)
	if errors.Is(err, workspace.ErrBranchVolumeUnavailable) {
		return nil, BranchEnsureReport{}, fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnavailable, task.ID, err)
	}
	if err != nil {
		return nil, BranchEnsureReport{}, err
	}
	present, err := workspace.BranchTreePresent(root)
	if err != nil {
		release()
		return nil, BranchEnsureReport{}, fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnread, task.ID, err)
	}
	if present {
		workspace.TouchBranchUse(root)
		return &BranchLease{Root: root, release: release}, BranchEnsureReport{Rebuilt: false}, nil
	}
	if rebuilder, ok := ws.(CheckpointBranchRebuilder); ok {
		if err := session.ClearWorkspaceCheckpointMark(task); err != nil {
			release()
			return nil, BranchEnsureReport{}, fmt.Errorf("clear checkpoint mark before rebuild %s: %w", task.ID, err)
		}
		rebuilt, err := rebuilder.RebuildRecoveredBranch(ctx, root, branchName(root))
		if err != nil {
			release()
			return nil, BranchEnsureReport{}, fmt.Errorf("rebuild worker branch %s from checkpoint: %w", task.ID, err)
		}
		if rebuilt {
			return &BranchLease{Root: root, release: release}, BranchEnsureReport{Rebuilt: true}, nil
		}
	}
	if strings.TrimSpace(task.WorkspaceOverlayPath) == "" || ws == nil {
		release()
		if BranchRecoverable(task) {
			return nil, BranchEnsureReport{}, fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnavailable, task.ID, ErrWorkerBranchCleared)
		}
		return nil, BranchEnsureReport{}, fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnavailable, task.ID, ErrWorkerBranchGone)
	}
	if err := session.ClearWorkspaceCheckpointMark(task); err != nil {
		release()
		return nil, BranchEnsureReport{}, fmt.Errorf("clear checkpoint mark before rebuild %s: %w", task.ID, err)
	}
	var materialized workspacebaseline.MaterializeReport
	var didRebuild bool
	_, err = ws.RebuildWorkerWorkspace(ctx, root, func(ctx context.Context, layout workspace.SandboxLayout, branchRoot string) error {
		report, err := workspacebaseline.Materialize(ctx, task.WorkspaceBaselinePath, task.WorkspaceOverlayPath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath), layout.Roots, branchRoot, currentStandIn(layout.Roots))
		if err != nil {
			return err
		}
		materialized = report
		didRebuild = true
		workerWorkspaceLog.Info("rebuilt worker branch", "job_id", task.ID, "files", report.Files,
			"bytes", report.Bytes, "deleted", report.Deleted, "unavailable", len(report.Unavailable), "substituted", len(report.Substituted))
		return nil
	})
	if err != nil {
		release()
		return nil, BranchEnsureReport{}, fmt.Errorf("rebuild worker branch %s: %w", task.ID, err)
	}
	return &BranchLease{Root: root, release: release}, BranchEnsureReport{Rebuilt: didRebuild, Materialize: materialized}, nil
}

// currentStandIn names the project file that stands in for an opaque baseline
// body, or "" when the project has no regular file there.
func currentStandIn(roots []projectroot.RootRef) func(path string) string {
	return func(path string) string {
		abs, err := workspacebaseline.CanonicalPath(roots, path)
		if err != nil {
			return ""
		}
		info, err := os.Lstat(abs)
		if err != nil || !info.Mode().IsRegular() {
			return ""
		}
		return abs
	}
}

func taskIDOrBlank(task *api.WorkerTask) string {
	if task == nil {
		return ""
	}
	return task.ID
}

// LeaseExistingBranch holds an existing branch without reconstructing it.
// When the tree is absent it returns a typed cause wrapped with
// ErrWorkerBranchUnavailable (ErrWorkerBranchCleared, ErrWorkerBranchGone, or
// workspace.ErrBranchVolumeUnavailable).
func LeaseExistingBranch(ctx context.Context, task *api.WorkerTask, opts BranchLeaseOptions) (*BranchLease, error) {
	if task == nil || !task.EffectiveScope().IsWrite() {
		return nil, fmt.Errorf("%w: %s is not a write worker: %w", ErrWorkerBranchUnavailable, taskIDOrBlank(task), ErrWorkerBranchGone)
	}
	root := strings.TrimSpace(task.WorkspaceRoot)
	if root == "" {
		return nil, fmt.Errorf("%w: %s has no branch: %w", ErrWorkerBranchUnavailable, task.ID, ErrWorkerBranchGone)
	}
	release, err := workspace.AcquireBranchUse(ctx, root)
	if errors.Is(err, workspace.ErrBranchVolumeUnavailable) {
		return nil, fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnavailable, task.ID, err)
	}
	if err != nil {
		return nil, err
	}
	present, err := workspace.BranchTreePresent(root)
	if err != nil {
		release()
		return nil, fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnread, task.ID, err)
	}
	if present {
		if opts.Touch {
			workspace.TouchBranchUse(root)
		}
		return &BranchLease{Root: root, release: release}, nil
	}
	release()
	if BranchRecoverable(task) {
		return nil, fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnavailable, task.ID, ErrWorkerBranchCleared)
	}
	return nil, fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnavailable, task.ID, ErrWorkerBranchGone)
}

// BranchJob is the retention-relevant state of one job that names a branch.
type BranchJob struct {
	ID        string
	ProjectID string
	// Branch names the job's branch directory: the job's own, or the lane
	// of the worker whose round it ran.
	Branch string
	// Sealed reports an ended round whose undecided changes are on record, so
	// its tree can be reclaimed and rebuilt.
	Sealed bool
}

func branchHasPublishedCheckpoint(branchRoot string) bool {
	_, _, ok := workspace.BranchCheckpoint(branchRoot)
	return ok
}

func branchJobSealed(status api.WorkerStatus, mergeStatus api.WorkerMergeStatus, overlayPath, branchRoot string) bool {
	if !status.IsTerminal() || (strings.TrimSpace(overlayPath) == "" && !branchHasPublishedCheckpoint(branchRoot)) {
		return false
	}
	switch mergeStatus {
	case api.WorkerMergeStatusPending, api.WorkerMergeStatusRebasing:
		return true
	case api.WorkerMergeStatusApplying, api.WorkerMergeStatusMerged, api.WorkerMergeStatusOrphaned,
		api.WorkerMergeStatusRejected, api.WorkerMergeStatusAborted:
	}
	return false
}

// RecoverOrphanedMergeApplies repairs landings that an earlier engine left
// unfinished. One that cannot be repaired now stays applying; the next promotion
// of it and the next start try again.
func (s *MergeService) RecoverOrphanedMergeApplies(ctx context.Context) error {
	if s == nil || s.Store == nil || s.Queue == nil {
		return fmt.Errorf("merge apply sweep requires queue and store")
	}
	settleCommittedPromotes(ctx, s.Queue, s.DataDir)
	ids, err := s.Store.ListMergeApplying(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		task, ok := s.Queue.Get(id)
		if !ok || task == nil {
			continue
		}
		if err := s.repairOrphanedApply(ctx, task); err != nil {
			slog.WarnContext(ctx, "orphaned merge apply repair deferred", "job_id", id, "err", err)
		}
	}
	return ctx.Err()
}

func (s *MergeService) repairOrphanedApply(ctx context.Context, task *api.WorkerTask) error {
	lock, err := acquirePromoteFileLock(ctx, s.hostDataDirFor(task))
	if err != nil {
		return err
	}
	defer lock.release()
	_, err = s.reclaimOrphanedApply(ctx, task, task.ID)
	return err
}

// mergeApplyClaim is one promotion's claim on its branch.
type mergeApplyClaim struct {
	jobID string
	token string
}

var errMergeApplyClaimLost = errors.New("merge apply claim lost")

func (s *MergeService) beginMergeClaim(ctx context.Context, jobID string) (mergeApplyClaim, error) {
	if s == nil || s.Store == nil {
		return mergeApplyClaim{}, fmt.Errorf("overlay promote requires a configured merge store")
	}
	token, claimed, err := s.Store.BeginMergeApply(ctx, jobID)
	if err != nil {
		return mergeApplyClaim{}, err
	}
	if !claimed {
		return mergeApplyClaim{}, s.reject(ctx, policycode.OverlayPromoteNotPending, map[string]any{"job_id": jobID})
	}
	return mergeApplyClaim{jobID: jobID, token: token}, nil
}

// releaseMergeClaim returns the branch to pending under the claim.
func (s *MergeService) releaseMergeClaim(ctx context.Context, claim mergeApplyClaim) error {
	cleanupCtx, cancel := promoteCleanupContext(ctx)
	defer cancel()
	return s.Store.ReleaseMergeApply(cleanupCtx, claim.jobID, claim.token)
}

func (s *MergeService) teardownBranch(ctx context.Context, task *api.WorkerTask) error {
	if s == nil || s.Workspace == nil || task == nil {
		return nil
	}
	if held, err := s.Lanes.Holds(ctx, task); err != nil || held {
		return err
	}
	cleanupCtx, cancel := promoteCleanupContext(ctx)
	defer cancel()
	if err := session.ClearWorkspaceCheckpointMark(task); err != nil {
		slog.WarnContext(cleanupCtx, "failed to clear workspace checkpoint mark before teardown", "job_id", task.ID, "error", err)
	}
	return s.Workspace.DestroyWorkerWorkspace(cleanupCtx, &workspace.Binding{
		ID:   task.ID,
		Root: task.WorkspaceRoot,
	})
}

// holdBranch leases the overlay's branch tree for a merge read, rebuilding a
// reclaimed tree. A tree that cannot be rebuilt rejects as not pending.
func (s *MergeService) holdBranch(ctx context.Context, jobID string) (*BranchLease, error) {
	if s.Branches == nil {
		return nil, fmt.Errorf("worker branch access unavailable")
	}
	task, exists := s.Queue.Get(jobID)
	checkpointed := exists && task != nil && session.CheckpointStoreDirForTask(task) != ""
	if checkpointed {
		if err := session.SyncTaskCheckpointToWorkspace(task, s.taskRootRefs(ctx, task)); err != nil {
			return nil, fmt.Errorf("rehydrate checkpoint branch: %w", err)
		}
	}
	_, lease, _, err := s.Branches.EnsureWorkerBranch(ctx, jobID)
	if err != nil {
		if errors.Is(err, ErrWorkerBranchUnavailable) {
			if checkpointed {
				return LeaseExistingBranch(ctx, task, BranchLeaseOptions{Touch: true})
			}
			return nil, s.reject(ctx, policycode.OverlayPromoteNotPending, map[string]any{
				"job_id": jobID, "reason": "overlay workspace unavailable",
			})
		}
		return nil, err
	}
	return lease, nil
}
