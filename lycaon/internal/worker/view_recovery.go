package worker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/bootrecovery"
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
	settled := bootrecovery.Items{Kind: "worker"}
	active := make(map[string][]string)
	for _, row := range rows {
		if !api.WorkerStatus(row.Status).IsTerminal() {
			name := workspace.BranchName(row.WorkspaceRelpath.String)
			active[name] = append(active[name], row.ID)
		}
	}
	// Which of several jobs a folder belongs to is unknown, so its report settles
	// none of them, and each is told of.
	for _, name := range slices.Sorted(maps.Keys(active)) {
		ids := active[name]
		if name != "" && len(ids) == 1 {
			continue
		}
		for _, id := range ids {
			settled.Fail(id, fmt.Errorf("worker folder %q has no unique active job", name))
		}
	}
	reports, err := views.RecoverWorkerViews(ctx)
	if err != nil {
		return errors.Join(settled.Err(), err)
	}
	for _, report := range reports {
		if report.Reason == recovery.ReasonVolumeUnavailable {
			continue
		}
		if report.Deletable() && !report.HadRuntime {
			continue
		}
		ids := active[report.WorkerID]
		if len(ids) != 1 {
			if report.Deletable() && report.Reason == recovery.ReasonRecovered {
				continue
			}
			for _, id := range ids {
				settled.Fail(id, &ViewRecoveryError{WorkerID: id, Reason: report.Reason, Interrupted: report.Interrupted, Cause: report.Err})
			}
			continue
		}
		id := ids[0]
		task, ok, err := queue.store.readTask(ctx, id)
		if err != nil {
			if stopped, stopErr := stopByHost(ctx, queue, id); !stopped || stopErr != nil {
				settled.Fail(id, fmt.Errorf("read the job of worker folder %s: %w", report.WorkerID, errors.Join(err, stopErr)))
			}
			continue
		}
		if !ok || task.Status.IsTerminal() || workspace.BranchName(task.WorkspaceRoot) != report.WorkerID {
			settled.Fail(id, errors.New("the job changed during recovery"))
			continue
		}
		if err := settled.Settle(ctx, id, func(ctx context.Context) error {
			return settleRecoveredTask(ctx, queue, queue.Branches, task, report)
		}); err != nil {
			return errors.Join(settled.Err(), err)
		}
	}
	return settled.Err()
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
