package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerViewRecovery settles the worker views an earlier engine process left behind.
type WorkerViewRecovery interface {
	RecoverWorkerViews(ctx context.Context) ([]recovery.WorkerRuntimeReport, error)
}

// ViewRecoveryError is the typed reason a worker could not resume after a restart. Its reason
// is the structured fact; its text is diagnostic only.
type ViewRecoveryError struct {
	WorkerID string
	Reason   recovery.RecoveryReason
	Cause    error
}

func (e *ViewRecoveryError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("worker %s view recovery failed (%s): %v", e.WorkerID, e.Reason, e.Cause)
	}
	return fmt.Sprintf("worker %s view recovery failed (%s)", e.WorkerID, e.Reason)
}

func (e *ViewRecoveryError) Unwrap() error { return e.Cause }

// RecoveredBranches finds the jobs of a recovered folder and gives a job its folder back.
type RecoveredBranches interface {
	WorkerBranches
	BranchFolders(ctx context.Context) (map[string][]BranchJob, error)
}

// SettleWorkerViewsAtStartup settles every recorded view, then resumes or fails each active
// worker that lost one. Runs before the poller can claim, so no live worker is in scope.
func SettleWorkerViewsAtStartup(ctx context.Context, queue WorkerQueue, branches RecoveredBranches, views WorkerViewRecovery) error {
	if views == nil {
		return nil
	}
	folders, err := branches.BranchFolders(ctx)
	if err != nil {
		return err
	}
	reports, err := views.RecoverWorkerViews(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, report := range reports {
		if report.Deletable() && !report.HadRuntime {
			continue
		}
		jobs := folders[report.WorkerID]
		if len(jobs) == 0 {
			workerWorkspaceLog.Warn("recovered worker view belongs to no recorded job", "workspace", report.WorkerID, "reason", report.Reason, "error", report.Err)
			continue
		}
		for _, job := range jobs {
			task, ok := queue.Get(job.ID)
			if !ok || task == nil || task.Status.IsTerminal() || strings.TrimSpace(task.WorkspaceRoot) == "" {
				continue
			}
			if err := settleRecoveredTask(ctx, queue, branches, task, report); err != nil {
				errs = append(errs, fmt.Errorf("recover worker %s view: %w", report.WorkerID, err))
			}
		}
	}
	return errors.Join(errs...)
}

func settleRecoveredTask(ctx context.Context, queue WorkerQueue, branches WorkerBranches, task *api.WorkerTask, report recovery.WorkerRuntimeReport) error {
	if !report.Deletable() {
		return fenceUnresolvedTask(ctx, queue, task.ID)
	}
	// Without a checkpoint the round can still go on from the view's own storage.
	unpublished := report.Reason == recovery.ReasonNoCheckpoint
	if report.Reason != recovery.ReasonRecovered && !unpublished {
		return failRecoveredTask(ctx, queue, task, &ViewRecoveryError{WorkerID: task.ID, Reason: report.Reason, Cause: report.Err})
	}
	_, lease, _, err := branches.EnsureWorkerBranch(ctx, task.ID)
	if errors.Is(err, ErrWorkerBranchUnread) || errors.Is(err, workspace.ErrBranchVolumeUnavailable) {
		// The next claim rebuilds it.
		workerWorkspaceLog.Warn("interrupted worker left to its next claim", "job_id", task.ID, "error", err)
		return nil
	}
	if err != nil {
		reason := recovery.ReasonCheckpointUnusable
		if unpublished {
			reason = report.Reason
		}
		return failRecoveredTask(ctx, queue, task, &ViewRecoveryError{WorkerID: task.ID, Reason: reason, Cause: err})
	}
	lease.Release()
	return nil
}

// fenceUnresolvedTask stops any claim. Cancellation recovery then retries settlement until the
// job can finish without deleting what custody still protects.
func fenceUnresolvedTask(ctx context.Context, queue WorkerQueue, jobID string) error {
	_, err := queue.RequestCancellation(ctx, jobID)
	return err
}

func failRecoveredTask(ctx context.Context, queue WorkerQueue, task *api.WorkerTask, failure *ViewRecoveryError) error {
	if task.Status == api.WorkerStatusRunning && strings.TrimSpace(task.ClaimToken) != "" {
		_, err := queue.Fail(ctx, task, failure)
		return err
	}
	// The typed reason is the record; the host writes no report for the worker.
	return queue.Cancel(ctx, task.ID, &api.WorkerResult{HintCode: string(failure.Reason)})
}
