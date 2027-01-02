package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/lycaon/lycaon/internal/workerrecords"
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
)

// BranchLeaseOptions controls side effects when leasing an existing branch.
// Human callers pass Touch: false so browsing never renews retention last-use.
type BranchLeaseOptions struct {
	StateRoot string
	Touch     bool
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

// CheckpointBranchRebuilder reconstructs a tree from its worker's retained checkpoint, and
// reports false when no checkpoint applies.
type CheckpointBranchRebuilder interface {
	RebuildRecoveredBranch(ctx context.Context, root string) (bool, error)
}

// EvictBranch applies the workspace recovery rules before reclaiming a sealed tree.
func (b *BranchService) EvictBranch(ctx context.Context, branchRoot string) error {
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	if evictor, ok := ws.(interface {
		EvictWorkerBranch(context.Context, string, *workspace.SavedBranch) error
	}); ok {
		stateRoot, err := b.store.jobs.DataDir()
		if err != nil {
			return err
		}
		if err := workspace.BranchVolumeAvailable(stateRoot, branchRoot); err != nil {
			return err
		}
		task, found, err := b.store.readTask(ctx, workspace.BranchName(branchRoot))
		if err != nil {
			return err
		}
		if !found || task.WorkspaceRoot != branchRoot || !branchJobSealed(task.Status, task.MergeStatus, task.WorkspaceOverlayPath, branchRoot) {
			return workspace.ErrBranchRetained
		}
		if err := workerrecords.CheckBranchRelease(ctx, b.store.queries, task.ID); err != nil {
			return err
		}
		return evictor.EvictWorkerBranch(ctx, branchRoot, &workspace.SavedBranch{
			Baseline: task.WorkspaceBaselinePath, Overlay: task.WorkspaceOverlayPath,
		})
	}
	return fmt.Errorf("worker workspace eviction unavailable")
}

// WorkerBranches materializes a job's branch tree on demand. A tree that
// retention reclaimed is rebuilt from the job's baseline and overlay records
// before the lease is handed back, so callers never see an evicted branch.
type WorkerBranches interface {
	EnsureWorkerBranch(ctx context.Context, jobID string) (*api.WorkerTask, *BranchLease, BranchEnsureReport, error)
	// Lineage reads what each write result of a chat carries.
	Lineage(ctx context.Context, projectID, sessionID string) (*resultlineage.Lineage, error)
}

// ensureWorkerBranch rebuilds the tree while holding its lease.
func ensureWorkerBranch(ctx context.Context, stateRoot string, task *api.WorkerTask, ws WorkerWorkspaceManager) (*BranchLease, BranchEnsureReport, error) {
	if task == nil || !task.EffectiveScope().IsWrite() {
		return nil, BranchEnsureReport{}, fmt.Errorf("%w: %s is not a write worker: %w", ErrWorkerBranchUnavailable, taskIDOrBlank(task), ErrWorkerBranchGone)
	}
	root := strings.TrimSpace(task.WorkspaceRoot)
	if root == "" {
		return nil, BranchEnsureReport{}, fmt.Errorf("%w: %s has no branch: %w", ErrWorkerBranchUnavailable, task.ID, ErrWorkerBranchGone)
	}
	release, err := workspace.AcquireBranchUse(ctx, stateRoot, root)
	if errors.Is(err, workspace.ErrBranchVolumeUnavailable) {
		return nil, BranchEnsureReport{}, fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnavailable, task.ID, err)
	}
	if err != nil {
		return nil, BranchEnsureReport{}, err
	}
	if ws == nil {
		release()
		return nil, BranchEnsureReport{}, ErrWorkerBranchUnavailable
	}
	if err := ws.CheckFolder(ctx, root); err != nil {
		release()
		return nil, BranchEnsureReport{}, fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnavailable, task.ID, err)
	}
	present, err := workspace.BranchTreePresent(root)
	if err != nil {
		release()
		return nil, BranchEnsureReport{}, err
	}
	if present {
		workspace.TouchBranchUse(stateRoot, root)
		return &BranchLease{Root: root, release: release}, BranchEnsureReport{Rebuilt: false}, nil
	}
	if rebuilder, ok := ws.(CheckpointBranchRebuilder); ok {
		rebuilt, err := rebuilder.RebuildRecoveredBranch(ctx, root)
		if err != nil {
			release()
			return nil, BranchEnsureReport{}, fmt.Errorf("rebuild worker branch %s from checkpoint: %w", task.ID, err)
		}
		if rebuilt {
			return &BranchLease{Root: root, release: release}, BranchEnsureReport{Rebuilt: true}, nil
		}
	}
	if strings.TrimSpace(task.WorkspaceOverlayPath) == "" {
		release()
		if BranchRecoverable(task) {
			return nil, BranchEnsureReport{}, fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnavailable, task.ID, ErrWorkerBranchCleared)
		}
		return nil, BranchEnsureReport{}, fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnavailable, task.ID, ErrWorkerBranchGone)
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

// LeasePreparedBranch opens a preparation before any job has used it, and never
// rebuilds one.
func (b *BranchService) LeasePreparedBranch(ctx context.Context, workerID string, generation int64) (*BranchLease, error) {
	lease, err := b.holdPreparedBranch(ctx, workerID, generation)
	if err != nil {
		return nil, err
	}
	if err := checkPreparedTree(lease.Root); err != nil {
		lease.Release()
		return nil, err
	}
	return lease, nil
}

// RestorePreparedBranch opens a preparation, and rebuilds a cleared one from its
// own checkpoint. It reports whether it rebuilt the tree.
func (b *BranchService) RestorePreparedBranch(ctx context.Context, workerID string, generation int64) (*BranchLease, bool, error) {
	lease, err := b.holdPreparedBranch(ctx, workerID, generation)
	if err != nil {
		return nil, false, err
	}
	rebuilt := false
	err = checkPreparedTree(lease.Root)
	if errors.Is(err, ErrWorkerBranchCleared) {
		rebuilt, err = b.rebuildPreparedTree(ctx, lease.Root)
	}
	if err != nil {
		lease.Release()
		return nil, false, err
	}
	return lease, rebuilt, nil
}

func (b *BranchService) holdPreparedBranch(ctx context.Context, workerID string, generation int64) (*BranchLease, error) {
	prep, err := b.store.queries.GetLatestWorkerWorkspacePreparation(ctx, workerID)
	if err != nil {
		return nil, err
	}
	if prep.Generation != generation {
		return nil, errors.New("worker preparation changed")
	}
	root := prep.PreparationRef
	stateRoot, err := b.store.jobs.DataDir()
	if err != nil {
		return nil, err
	}
	release, err := workspace.AcquireBranchUse(ctx, stateRoot, root)
	if err != nil {
		return nil, err
	}
	return &BranchLease{Root: root, release: release}, nil
}

func checkPreparedTree(root string) error {
	origin, err := workspace.ReadBranchOrigin(root)
	if err != nil {
		return errors.Join(ErrWorkerBranchUnread, err)
	}
	snap, ok := workspace.BranchWorkspaceState(root)
	if !ok || snap.Readiness == claim.StateRecoveryRequired || snap.Readiness == claim.StateFailedPreparation {
		return ErrWorkerBranchUnread
	}
	switch origin {
	case workspace.BranchUnknown:
		return ErrWorkerBranchUnread
	case workspace.BranchLost:
		return ErrWorkerBranchGone
	case workspace.BranchRecoverable:
		return ErrWorkerBranchCleared
	case workspace.BranchPresent:
		if _, err := workspace.LoadBranchLayout(root); err != nil {
			return errors.Join(ErrWorkerBranchUnread, err)
		}
		return nil
	default:
		return ErrWorkerBranchUnread
	}
}

func (b *BranchService) rebuildPreparedTree(ctx context.Context, root string) (bool, error) {
	rebuilder, ok := b.workspaces().(CheckpointBranchRebuilder)
	if !ok {
		return false, ErrWorkerBranchUnread
	}
	rebuilt, err := rebuilder.RebuildRecoveredBranch(ctx, root)
	if err != nil {
		return false, err
	}
	if _, err := workspace.LoadBranchLayout(root); err != nil {
		return false, err
	}
	return rebuilt, nil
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
	release, err := workspace.AcquireBranchUse(ctx, opts.StateRoot, root)
	if errors.Is(err, workspace.ErrBranchVolumeUnavailable) {
		return nil, fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnavailable, task.ID, err)
	}
	if err != nil {
		return nil, err
	}
	present, err := workspace.BranchTreePresent(root)
	if err != nil {
		release()
		return nil, err
	}
	if present {
		if opts.Touch {
			workspace.TouchBranchUse(opts.StateRoot, root)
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
	// Sealed reports a completed overlay whose changes are on record, so its
	// tree can be reclaimed and rebuilt.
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

// RecoverOrphanedMergeApplies repairs expired promotion leases. It lists again
// at once after a pass that repaired one and waits a lease interval only when
// the remaining leases are still live. A merge that cannot be repaired is reported
// once and waits for the next start.
func (s *MergeService) RecoverOrphanedMergeApplies(ctx context.Context) error {
	if s == nil || s.Store == nil || s.Queue == nil {
		return fmt.Errorf("merge apply sweep requires queue and store")
	}
	settleCommittedPromotes(ctx, s.Queue, s.DataDir)
	merges := bootrecovery.Items{Kind: "merge"}
	failed := map[string]bool{}
	for {
		ids, err := s.Store.ListMergeApplying(ctx)
		if err != nil {
			return errors.Join(merges.Err(), err)
		}
		ids = slices.DeleteFunc(ids, func(id string) bool { return failed[id] })
		if len(ids) == 0 {
			return merges.Err()
		}
		progressed := false
		for _, id := range ids {
			if err := merges.Settle(ctx, id, func(ctx context.Context) error {
				repaired, err := s.repairOrphanedApply(ctx, id)
				failed[id] = err != nil
				progressed = progressed || repaired || err != nil
				return err
			}); err != nil {
				return errors.Join(merges.Err(), err)
			}
		}
		if progressed {
			continue
		}
		select {
		case <-ctx.Done():
			return errors.Join(merges.Err(), ctx.Err())
		case <-time.After(mergeApplyLease / 3):
		}
	}
}

// repairOrphanedApply repairs one merge whose lease expired and reports whether it did.
func (s *MergeService) repairOrphanedApply(ctx context.Context, id string) (bool, error) {
	task, err := s.Store.ReadableJob(ctx, id)
	if err != nil {
		return false, fmt.Errorf("read the job of an unfinished merge: %w", err)
	}
	if task.MergeStatus != api.WorkerMergeStatusApplying {
		return false, nil
	}
	lock, err := s.lockPromotion(ctx, task)
	if err != nil {
		return false, err
	}
	defer lock.release()
	return s.reclaimOrphanedApply(ctx, task, id)
}

// mergeApplyClaim holds one promotion lease.
type mergeApplyClaim struct {
	store         MergeStore
	jobID         string
	token         string
	cancel        context.CancelCauseFunc
	heartbeatStop context.CancelFunc
	heartbeatDone chan struct{}
	stopOnce      sync.Once
}

var errMergeApplyClaimLost = errors.New("merge apply claim lost")

var mergeApplyHeartbeatInterval = mergeApplyLease / 3

func (s *MergeService) beginMergeClaim(ctx context.Context, jobID string) (*mergeApplyClaim, context.Context, error) {
	if s == nil || s.Store == nil {
		return nil, nil, fmt.Errorf("overlay promote requires a configured merge store")
	}
	token, claimed, err := s.Store.BeginMergeApply(ctx, jobID)
	if err != nil {
		return nil, nil, err
	}
	if !claimed {
		return nil, nil, s.reject(ctx, policycode.OverlayPromoteNotPending, map[string]any{"job_id": jobID})
	}
	claimCtx, cancel := context.WithCancelCause(ctx)
	claim := &mergeApplyClaim{store: s.Store, jobID: jobID, token: token, cancel: cancel}
	claim.startHeartbeat(ctx)
	return claim, claimCtx, nil
}

// startHeartbeat renews the apply lease for the duration of the apply.
func (claim *mergeApplyClaim) startHeartbeat(ctx context.Context) {
	hbCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	claim.heartbeatStop = cancel
	claim.heartbeatDone = done
	go func() {
		defer close(done)
		ticker := time.NewTicker(mergeApplyHeartbeatInterval)
		defer ticker.Stop()
		tick := workcount.StartPeriodic("worker.mergeApplyClaim.startHeartbeat", mergeApplyHeartbeatInterval)
		defer tick.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				tick.Wake()
				renewed, err := claim.store.RenewMergeApply(hbCtx, claim.jobID, claim.token)
				if err != nil || !renewed {
					slog.WarnContext(hbCtx, "merge apply lease renewal lost", "job_id", claim.jobID, "err", err)
					claim.cancel(errMergeApplyClaimLost)
					return
				}
			}
		}
	}()
}

func (claim *mergeApplyClaim) stop() {
	if claim == nil {
		return
	}
	claim.stopOnce.Do(func() {
		claim.heartbeatStop()
		<-claim.heartbeatDone
		claim.cancel(nil)
	})
}

// release returns the branch to pending under the claim.
func (claim *mergeApplyClaim) release(ctx context.Context) error {
	claim.stop()
	cleanupCtx, cancel := promoteCleanupContext(ctx)
	defer cancel()
	return claim.store.ReleaseMergeApply(cleanupCtx, claim.jobID, claim.token)
}

func (s *MergeService) teardownBranch(ctx context.Context, jobID string) error {
	if s.Store == nil {
		return nil
	}
	err := s.Store.ReleaseDisposedBranch(ctx, jobID, s.Workspace)
	if err != nil {
		slog.WarnContext(ctx, "worker folder cleanup deferred", "job_id", jobID, "err", err)
	}
	return err
}

// publishHeldOverlayCapture publishes a legacy sealed overlay into the checkpoint
// store while the caller already holds the branch address lock.
func publishHeldOverlayCapture(ctx context.Context, chat ChatResults, task *api.WorkerTask, publisher sealedOverlayPublisher) error {
	if task == nil || task.WorkspaceOverlayPath == "" || task.WorkspaceRoot == "" {
		return nil
	}
	roots, err := workspace.LoadBranchRoots(task.WorkspaceRoot)
	if err != nil {
		return err
	}
	result, ok := chat.Result(task.ID)
	if !ok {
		return fmt.Errorf("worker result %s missing from lineage", task.ID)
	}
	_, err = publishCapture(ctx, task, roots, result, publisher)
	return err
}

// A published result needs its address held, never a copy in the worker tree.
func (s *MergeService) holdBranch(ctx context.Context, chat ChatResults, task *api.WorkerTask) (*BranchLease, error) {
	if s.Branches == nil {
		return nil, fmt.Errorf("worker branch access unavailable")
	}
	if task.WorkspaceRoot != "" {
		release, err := workspace.HoldBranchAddress(ctx, s.DataDir, task.WorkspaceRoot)
		if err != nil {
			return nil, err
		}
		if err := publishHeldOverlayCapture(ctx, chat, task, s.Workspace); err != nil && !errors.Is(err, workspace.ErrUnpinnedSealedBase) {
			release()
			return nil, err
		}
		_, _, published, err := session.OpenTaskCheckpointStore(ctx, task, "")
		if err != nil {
			release()
			return nil, err
		}
		if published {
			return &BranchLease{Root: task.WorkspaceRoot, release: release}, nil
		}
		release()
	}
	_, lease, _, err := s.Branches.EnsureWorkerBranch(ctx, task.ID)
	if errors.Is(err, ErrWorkerBranchUnavailable) {
		return nil, s.reject(ctx, policycode.OverlayPromoteNotPending, map[string]any{
			"job_id": task.ID, "reason": "overlay workspace unavailable",
		})
	}
	return lease, err
}
