package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/workerrecords"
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
	WorkerID    string
	Reason      recovery.RecoveryReason
	Interrupted *recovery.InterruptedWorkingRecord
	Cause       error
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
func SettleWorkerViewsAtStartup(ctx context.Context, queue *SQLQueue, views WorkerViewRecovery) error {
	if views == nil {
		return nil
	}
	// A lane's runtime keeps its folder name across jobs. The current job
	// can therefore be different from the job that opened the folder.
	rows, err := queue.store.queries.ListWorkerJobsForBranchRetention(ctx)
	if err != nil {
		return err
	}
	active := make(map[string]string)
	for _, row := range rows {
		if api.WorkerStatus(row.Status).IsTerminal() {
			continue
		}
		name := workspace.BranchName(row.WorkspaceRelpath.String)
		if name == "" || active[name] != "" {
			return fmt.Errorf("worker folder %q has no unique active job", name)
		}
		active[name] = row.ID
	}
	reports, err := views.RecoverWorkerViews(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, report := range reports {
		if report.Reason == recovery.ReasonVolumeUnavailable {
			continue
		}
		if report.Deletable() && !report.HadRuntime {
			continue
		}
		id := active[report.WorkerID]
		if id == "" {
			continue
		}
		task, ok, err := queue.store.readTask(ctx, id)
		if err != nil {
			if stopped, stopErr := stopByHost(ctx, queue, id); !stopped || stopErr != nil {
				errs = append(errs, fmt.Errorf("recover job %s in worker view %s: %w", id, report.WorkerID, errors.Join(err, stopErr)))
			}
			continue
		}
		if !ok || task.Status.IsTerminal() || workspace.BranchName(task.WorkspaceRoot) != report.WorkerID {
			errs = append(errs, fmt.Errorf("worker %s changed during recovery", id))
			continue
		}
		if err := settleRecoveredTask(ctx, queue, queue.Branches, task, report); err != nil {
			errs = append(errs, fmt.Errorf("recover worker %s view: %w", report.WorkerID, err))
		}
	}
	return errors.Join(errs...)
}

func settleRecoveredTask(ctx context.Context, queue WorkerQueue, branches WorkerBranches, task *api.WorkerTask, report recovery.WorkerRuntimeReport) error {
	if !report.Deletable() {
		return fenceUnresolvedTask(ctx, queue, task.ID)
	}
	failed := ViewRecoveryError{WorkerID: task.ID, Reason: report.Reason, Interrupted: report.Interrupted, Cause: report.Err}
	switch report.Reason {
	case recovery.ReasonRecovered:
		failed.Reason = recovery.ReasonCheckpointUnusable
	case recovery.ReasonNoCheckpoint:
		// The working storage can still hold all of the round's work.
	default:
		return failRecoveredTask(ctx, queue, task, &failed)
	}
	_, lease, _, err := branches.EnsureWorkerBranch(ctx, task.ID)
	if errors.Is(err, ErrWorkerBranchUnread) {
		return fenceUnresolvedTask(ctx, queue, task.ID)
	}
	if err != nil {
		failed.Cause = err
		return failRecoveredTask(ctx, queue, task, &failed)
	}
	lease.Release()
	return nil
}

// fenceUnresolvedTask stops any claim. Cancellation recovery then retries settlement until the
// job can finish without deleting what custody still protects.
func fenceUnresolvedTask(ctx context.Context, queue WorkerQueue, jobID string) error {
	_, err := stopByHost(ctx, queue, jobID)
	return err
}

func stopByHost(ctx context.Context, queue WorkerQueue, jobID string) (bool, error) {
	return queue.RequestCancellation(ctx, jobID, workerrecords.NewStop(workerrecords.StopByHost, ""))
}

func failRecoveredTask(ctx context.Context, queue WorkerQueue, task *api.WorkerTask, failure *ViewRecoveryError) error {
	if task.Status == api.WorkerStatusRunning && strings.TrimSpace(task.ClaimToken) != "" {
		_, err := queue.Fail(ctx, task, failure)
		return err
	}
	// The typed reason is the record; the host writes no report for the worker.
	return queue.Cancel(ctx, task.ID, &api.WorkerResult{HintCode: string(failure.Reason)})
}
