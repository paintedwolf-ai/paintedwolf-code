package resultlanding

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// RecoverOrphanedMergeApplies repairs expired promotion leases. It lists again
// at once after a pass that repaired one and waits a lease interval only when
// the remaining leases are still live.
func (s *MergeService) RecoverOrphanedMergeApplies(ctx context.Context) error {
	if s == nil || s.Store == nil || s.Queue == nil {
		return fmt.Errorf("merge apply sweep requires queue and store")
	}
	settleCommittedPromotes(ctx, s.Queue, s.DataDir)
	for {
		ids, err := s.Store.ListMergeApplying(ctx)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		repaired := false
		for _, id := range ids {
			task, ok := s.Queue.Get(id)
			if !ok || task == nil || task.MergeStatus != api.WorkerMergeStatusApplying {
				continue
			}
			lock, lockErr := acquirePromoteFileLock(ctx, s.hostDataDirFor(task))
			if lockErr != nil {
				return lockErr
			}
			reclaimed, err := s.reclaimOrphanedApply(ctx, task, id)
			if err != nil {
				slog.WarnContext(ctx, "orphaned merge apply repair deferred", "job_id", id, "err", err)
			}
			repaired = repaired || (reclaimed && err == nil)
			lock.release()
		}
		if repaired {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(worker.MergeApplyLease / 3):
		}
	}
}

// mergeApplyClaim holds one promotion lease.
type mergeApplyClaim struct {
	jobID         string
	token         string
	cancel        context.CancelCauseFunc
	heartbeatStop context.CancelFunc
	heartbeatDone chan struct{}
	stopOnce      sync.Once
}

var mergeApplyHeartbeatInterval = worker.MergeApplyLease / 3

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
	claim := &mergeApplyClaim{jobID: jobID, token: token, cancel: cancel}
	s.startMergeHeartbeat(ctx, claim)
	return claim, claimCtx, nil
}

// startMergeHeartbeat renews the apply lease for the duration of the apply.
func (s *MergeService) startMergeHeartbeat(ctx context.Context, claim *mergeApplyClaim) {
	hbCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	claim.heartbeatStop = cancel
	claim.heartbeatDone = done
	go func() {
		defer close(done)
		ticker := time.NewTicker(mergeApplyHeartbeatInterval)
		defer ticker.Stop()
		tick := workcount.StartPeriodic("worker.MergeService.startMergeHeartbeat", mergeApplyHeartbeatInterval)
		defer tick.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				tick.Wake()
				renewed, err := s.Store.RenewMergeApply(hbCtx, claim.jobID, claim.token)
				if err != nil || !renewed {
					slog.WarnContext(hbCtx, "merge apply lease renewal lost", "job_id", claim.jobID, "err", err)
					claim.cancel(worker.ErrMergeApplyLeaseLost)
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

// stopOnPanic, deferred by a promotion, stops renewing the lease of one that
// panicked, so the lease expires and recovery reclaims it as after a crash.
func (claim *mergeApplyClaim) stopOnPanic() {
	if recovered := recover(); recovered != nil {
		claim.stop()
		panic(recovered)
	}
}

// releaseMergeClaim returns the branch to pending under the claim.
func (s *MergeService) releaseMergeClaim(ctx context.Context, claim *mergeApplyClaim) error {
	claim.stop()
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
// reclaimed tree for legacy baseline-backed overlays. Checkpoint-backed results
// are read directly from the immutable checkpoint store without writing to or
// rebuilding the worker's workspace.
func (s *MergeService) holdBranch(ctx context.Context, jobID string) (*worker.BranchLease, error) {
	if s.Branches == nil {
		return nil, fmt.Errorf("worker branch access unavailable")
	}
	task, exists := s.Queue.Get(jobID)
	if exists && task != nil && session.CheckpointStoreDirForTask(task) != "" {
		if _, _, hasCP, err := session.OpenTaskCheckpointStore(task, ""); err != nil {
			return nil, fmt.Errorf("open sealed checkpoint: %w", err)
		} else if hasCP {
			return &worker.BranchLease{}, nil
		}
	}
	_, lease, _, err := s.Branches.EnsureWorkerBranch(ctx, jobID)
	if err != nil {
		if errors.Is(err, worker.ErrWorkerBranchUnavailable) {
			return nil, s.reject(ctx, policycode.OverlayPromoteNotPending, map[string]any{
				"job_id": jobID, "reason": "overlay workspace unavailable",
			})
		}
		return nil, err
	}
	return lease, nil
}
