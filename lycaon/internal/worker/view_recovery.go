package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerViewRecovery settles the worker views an earlier engine process left behind.
type WorkerViewRecovery interface {
	RecoverWorkerViews(ctx context.Context, finish workspace.SettleRecoveredJobs) ([]recovery.WorkerRuntimeReport, error)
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

// SettleWorkerViewsAtStartup settles every recorded view, then resumes or fails each active
// worker that lost one. Runs before the poller can claim, so no live worker is in scope.
func SettleWorkerViewsAtStartup(ctx context.Context, queue WorkerQueue, branches *BranchService, views WorkerViewRecovery) error {
	if views == nil {
		return nil
	}
	finish := func(ctx context.Context, reports []recovery.WorkerRuntimeReport) error {
		return settleReportedJobs(ctx, queue, branches, reports)
	}
	reports, err := views.RecoverWorkerViews(ctx, finish)
	return errors.Join(err, finish(ctx, reports))
}

func settleReportedJobs(ctx context.Context, queue WorkerQueue, branches *BranchService, reports []recovery.WorkerRuntimeReport) error {
	if len(reports) == 0 {
		return nil
	}
	var errs []error
	owners, err := branches.recordedBranchJobs(ctx)
	if err != nil {
		return fmt.Errorf("read worker folder bindings: %w", err)
	}
	for _, report := range reports {
		jobs := owners[report.Branch]
		if len(jobs) == 0 {
			workerWorkspaceLog.Warn("recovered folder has no recorded job", "branch", report.Branch,
				"reason", report.Reason, "error", report.Err)
			continue
		}
		for _, job := range jobs {
			if api.WorkerStatus(job.Status).IsTerminal() {
				continue
			}
			if err := settleBoundJob(ctx, queue, branches, job.ID, report); err != nil {
				errs = append(errs, fmt.Errorf("recover job %s in folder %s: %w", job.ID, report.Branch, err))
			}
		}
	}
	return errors.Join(errs...)
}

func settleBoundJob(ctx context.Context, queue WorkerQueue, branches WorkerBranches, jobID string, report recovery.WorkerRuntimeReport) error {
	if report.Deletable() && !report.HadRuntime {
		return nil
	}
	task, ok, err := queue.ReadTask(ctx, jobID)
	if err != nil {
		workerWorkspaceLog.Warn("cannot read job for recovered folder", "job_id", jobID, "error", err)
		return fenceUnresolvedTask(ctx, queue, jobID)
	}
	if !ok || task == nil || task.Status.IsTerminal() || enginepaths.BranchNameOf(task.WorkspaceRoot) != report.Branch {
		return nil
	}
	return settleRecoveredTask(ctx, queue, branches, task, report)
}

func settleRecoveredTask(ctx context.Context, queue WorkerQueue, branches WorkerBranches, task *api.WorkerTask, report recovery.WorkerRuntimeReport) error {
	if !report.Deletable() {
		if _, held := workspace.BranchHeld(task.WorkspaceRoot); held {
			return nil // the queue gives the job out once the folder is free
		}
		return fenceUnresolvedTask(ctx, queue, task.ID)
	}
	if report.Reason != recovery.ReasonRecovered {
		return failRecoveredTask(ctx, queue, task, &ViewRecoveryError{WorkerID: task.ID, Reason: report.Reason, Cause: report.Err})
	}
	_, lease, _, err := branches.EnsureWorkerBranch(ctx, task.ID)
	if err != nil {
		return failRecoveredTask(ctx, queue, task, &ViewRecoveryError{WorkerID: task.ID, Reason: recovery.ReasonCheckpointUnusable, Cause: err})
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
