package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// CancelService cancels coordinator-spawned workers and returns a change report.
type CancelService struct {
	Cancellations WorkerCancellationProjection
	Queue         WorkerQueue
	Tasks         WorkerTasks
	Events        TerminalNotice
	Reports       ChangeReportDeps
	Reject        *guidance.StaticRejectFormatter
	// Results names the worker and result a refused job belongs to.
	Names        JobNamer
	OnJobSettled func(ctx context.Context, childSessionID, jobID string) error
}

func readTaskForCancel(ctx context.Context, tasks WorkerTasks, jobID string) (*api.WorkerTask, bool, error) {
	task, ok, err := tasks.ReadTask(ctx, jobID)
	if err == nil {
		return task, ok, nil
	}
	readable, damaged, readErr := jobstate.ReadableTask(task, err)
	if readErr != nil {
		return nil, false, readErr
	}
	if damaged {
		return readable, true, nil
	}
	return nil, false, nil
}

// CancelJob is a person's stop from the worker pane: it fences at once with
// no model call.
func (s *CancelService) CancelJob(ctx context.Context, jobID, reason string) (api.WorkerCancelResult, error) {
	jobID = strings.TrimSpace(jobID)
	if s == nil || s.Queue == nil || s.Tasks == nil {
		return api.WorkerCancelResult{}, fmt.Errorf("worker cancel not configured")
	}
	task, ok, err := readTaskForCancel(context.WithoutCancel(ctx), s.Tasks, jobID)
	if err != nil {
		return api.WorkerCancelResult{}, err
	}
	if !ok {
		return api.WorkerCancelResult{}, s.reject(ctx, policycode.WorkerCancelNotFound, map[string]any{"job_id": jobID})
	}
	stop := workerrecords.NewStop(workerrecords.StopByPerson, reason)
	if task.Status == api.WorkerStatusCanceled {
		return s.cancelTask(ctx, task, strings.TrimSpace(task.ParentSessionID), stop)
	}
	if _, err := s.Queue.RequestCancellation(ctx, jobID, stop); err != nil {
		return api.WorkerCancelResult{}, err
	}
	return s.cancelTask(ctx, task, strings.TrimSpace(task.ParentSessionID), stop)
}

// CancelForSession cancels jobID when it belongs to sessionID. A running worker
// closes out itself for the stop its records hold; any other is canceled here.
func (s *CancelService) CancelForSession(ctx context.Context, sessionID, jobID, reason string) (api.WorkerCancelResult, error) {
	sessionID = strings.TrimSpace(sessionID)
	jobID = strings.TrimSpace(jobID)
	if s == nil || s.Queue == nil || s.Tasks == nil {
		return api.WorkerCancelResult{}, fmt.Errorf("worker cancel not configured")
	}
	task, ok, err := readTaskForCancel(context.WithoutCancel(ctx), s.Tasks, jobID)
	if err != nil {
		return api.WorkerCancelResult{}, err
	}
	if !ok {
		return api.WorkerCancelResult{}, s.reject(ctx, policycode.WorkerCancelNotFound, map[string]any{"job_id": jobID})
	}
	if strings.TrimSpace(task.ParentSessionID) != sessionID {
		return api.WorkerCancelResult{}, s.reject(ctx, policycode.WorkerCancelSessionMismatch, map[string]any{"job_id": jobID})
	}
	return s.cancelTask(ctx, task, sessionID, workerrecords.NewStop(workerrecords.StopByCoordinator, reason))
}

// AbortWorkerJobs immediately aborts only the specified unsettled jobs belonging to projectID.
func (s *CancelService) AbortWorkerJobs(ctx context.Context, projectID string, jobIDs []string, reason string) error {
	if s == nil || s.Queue == nil || s.Tasks == nil || len(jobIDs) == 0 {
		return nil
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil
	}
	want := make(map[string]struct{}, len(jobIDs))
	for _, id := range jobIDs {
		if id = strings.TrimSpace(id); id != "" {
			want[id] = struct{}{}
		}
	}
	if len(want) == 0 {
		return nil
	}
	fenceCtx, cancel := cancellationFenceContext(ctx)
	defer cancel()
	tasks, err := s.Tasks.List(fenceCtx, projectID, api.WorkerStatusUnsettledValues()...)
	if err != nil {
		return err
	}
	var selected []api.WorkerTask
	for _, task := range tasks {
		if _, ok := want[task.ID]; ok {
			selected = append(selected, task)
		}
	}
	stop := workerrecords.NewStop(workerrecords.StopByPerson, reason)
	cancelErr := requestWorkerCancellations(ctx, s.Queue, selected, stop)
	for _, task := range selected {
		// The caller looks again and names a worker that has not exited by then.
		releaseCtx, release := workerReleaseContext(ctx, defaultRunStopReleaseTimeout)
		cancelErr = errors.Join(cancelErr, s.abortTask(releaseCtx, task, stop))
		release()
	}
	return cancelErr
}

// AbortAllWorkers immediately aborts every active job, including parked waits (session stop / shutdown).
// It waits for them as long as ctx allows: a chat is deleted only once its workers have exited.
func (s *CancelService) AbortAllWorkers(ctx context.Context, sessionID, projectID, reason string) error {
	if s == nil || s.Queue == nil || s.Tasks == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	projectID = strings.TrimSpace(projectID)
	if sessionID == "" {
		return nil
	}
	fenceCtx, cancel := cancellationFenceContext(ctx)
	defer cancel()
	tasks, err := s.Tasks.ListBySession(
		fenceCtx,
		projectID,
		sessionID,
		api.WorkerStatusUnsettledValues()...,
	)
	if err != nil {
		return err
	}
	return s.abortTasks(ctx, tasks, reason)
}

func (s *CancelService) abortTasks(ctx context.Context, tasks []api.WorkerTask, reason string) error {
	stop := workerrecords.NewStop(workerrecords.StopByPerson, reason)
	cancelErr := requestWorkerCancellations(ctx, s.Queue, tasks, stop)
	for _, task := range tasks {
		cancelErr = errors.Join(cancelErr, s.abortTask(ctx, task, stop))
	}
	return cancelErr
}

func (s *CancelService) abortTask(ctx context.Context, task api.WorkerTask, stop workerrecords.Stop) error {
	_, err := s.cancelTask(ctx, &task, strings.TrimSpace(task.ParentSessionID), stop)
	var reject *toolrejection.ToolReject
	if err == nil || errors.As(err, &reject) && reject.Code == policycode.WorkerCancelTerminal {
		return nil
	}
	return fmt.Errorf("cancel worker %s: %w", task.ID, err)
}

// requestWorkerCancellations records one stop for the whole batch and fences it
// before waiting for any one worker to exit.
func requestWorkerCancellations(ctx context.Context, queue WorkerQueue, tasks []api.WorkerTask, stop workerrecords.Stop) error {
	fenceCtx, cancel := cancellationFenceContext(ctx)
	defer cancel()
	var errs []error
	for _, task := range tasks {
		if _, err := queue.RequestCancellation(fenceCtx, task.ID, stop); err != nil {
			errs = append(errs, fmt.Errorf("fence worker %s cancellation: %w", task.ID, err))
		}
	}
	return errors.Join(errs...)
}

func canceledResultForTask(task api.WorkerTask) api.WorkerCancelResult {
	res := api.WorkerCancelResult{
		JobID:     task.ID,
		Status:    api.WorkerStatusCanceled,
		AgentType: task.AgentType,
	}
	if task.Result != nil {
		res.Result = *task.Result
		if task.Result.ChangeReport != nil {
			res.Report = *task.Result.ChangeReport
		}
	}
	return res
}

func (s *CancelService) followingRoundToStop(ctx context.Context, jobID string, stop workerrecords.Stop) (*api.WorkerTask, bool, error) {
	sq, ok := s.Queue.(*SQLQueue)
	if !ok {
		return nil, false, nil
	}
	readCtx := context.WithoutCancel(ctx)
	nextJobID, err := requestWorkerStopByJob(readCtx, sq, jobID, stop)
	if err != nil || nextJobID == "" {
		return nil, false, err
	}
	nextTask, found, err := readTaskForCancel(readCtx, s.Tasks, nextJobID)
	if err != nil {
		return nil, false, err
	}
	if !found || nextTask == nil {
		return nil, false, s.reject(ctx, policycode.WorkerCancelNotFound, map[string]any{"job_id": nextJobID})
	}
	return nextTask, true, nil
}

func (s *CancelService) cancelTask(ctx context.Context, task *api.WorkerTask, sessionID string, stop workerrecords.Stop) (api.WorkerCancelResult, error) {
	if task == nil {
		return api.WorkerCancelResult{}, fmt.Errorf("task required")
	}
	jobID := strings.TrimSpace(task.ID)
	if task.Status == api.WorkerStatusCanceled {
		if nextTask, ok, err := s.followingRoundToStop(ctx, jobID, stop); err != nil || ok {
			if err != nil {
				return api.WorkerCancelResult{}, err
			}
			return s.cancelTask(ctx, nextTask, sessionID, stop)
		}
		return canceledResultForTask(*task), nil
	}
	if task.Status.IsTerminal() {
		return api.WorkerCancelResult{}, s.reject(ctx, policycode.WorkerCancelTerminal, map[string]any{
			"job_id": jobID,
			"status": string(task.Status),
		})
	}

	if task.Status == api.WorkerStatusRunning && stop.By == workerrecords.StopByCoordinator && strings.TrimSpace(task.ChildSessionID) != "" {
		// The poller finalizes cancellation after the worker closeout.
		return api.WorkerCancelResult{JobID: task.ID, Status: task.Status, AgentType: task.AgentType}, nil
	}
	return s.cancelImmediate(ctx, task, sessionID, stop)
}

func (s *CancelService) cancelImmediate(ctx context.Context, task *api.WorkerTask, sessionID string, stop workerrecords.Stop) (api.WorkerCancelResult, error) {
	jobID := strings.TrimSpace(task.ID)
	if err := s.Queue.StopExecution(ctx, jobID); err != nil {
		if isWorkerReleaseTimeout(ctx, err) {
			slog.WarnContext(ctx, "fenced worker did not exit within release timeout; poller will settle cancellation",
				"component", "worker", "job_id", jobID, "session_id", sessionID)
			current, ok, err := readTaskForCancel(context.WithoutCancel(ctx), s.Tasks, jobID)
			if err != nil {
				return api.WorkerCancelResult{}, err
			}
			if ok {
				task = current
			}
			return api.WorkerCancelResult{
				JobID:     task.ID,
				Status:    task.Status,
				AgentType: task.AgentType,
			}, nil
		}
		return api.WorkerCancelResult{}, err
	}
	settleCtx := context.WithoutCancel(ctx)
	current, ok, err := readTaskForCancel(settleCtx, s.Tasks, jobID)
	if err != nil {
		return api.WorkerCancelResult{}, err
	}
	if ok {
		task = current
	}
	// A task a concurrent stop already canceled still gets this stop's transcript record,
	// unless settlement already admitted a following round that must be stopped instead.
	if task.Status.IsTerminal() {
		if nextTask, ok, err := s.followingRoundToStop(settleCtx, jobID, stop); err != nil || ok {
			if err != nil {
				return api.WorkerCancelResult{}, err
			}
			return s.cancelImmediate(ctx, nextTask, sessionID, stop)
		}
		if task.Status != api.WorkerStatusCanceled {
			return api.WorkerCancelResult{}, s.reject(ctx, policycode.WorkerCancelTerminal, map[string]any{"job_id": jobID, "status": string(task.Status)})
		}
	}
	var result api.WorkerResult
	if task.Status == api.WorkerStatusCanceled && task.Result != nil {
		result = *task.Result
		if result.ChangeReport == nil {
			result.ChangeReport = &api.WorkerChangeReport{}
		}
	} else {
		result = hostCancellationResult(settleCtx, *task, stop.Reason, s.reports())
		if err := s.Queue.FinishCanceled(settleCtx, jobID, &result); err != nil {
			return api.WorkerCancelResult{}, err
		}
	}
	report := *result.ChangeReport
	if s.OnJobSettled != nil {
		// Delivering the canceled outcome repeats this and retries a failure.
		if err := s.OnJobSettled(settleCtx, task.ChildSessionID, jobID); err != nil {
			slog.WarnContext(settleCtx, "settle canceled worker watches", "component", "worker", "job_id", jobID, "err", err)
		}
	}
	if s.Cancellations != nil && sessionID != "" {
		// Delivery may write this record first, from the same committed result.
		if err := s.Cancellations.Append(settleCtx, sessionID, workeroutcomes.CancellationInput{
			JobID:          jobID,
			AgentType:      task.AgentType,
			ChildSessionID: task.ChildSessionID,
			Report:         report,
			Result:         result,
		}); err != nil {
			return api.WorkerCancelResult{}, err
		}
		s.Events.Terminal(settleCtx, sessionID, jobID)
	}
	return api.WorkerCancelResult{
		JobID:     jobID,
		Status:    api.WorkerStatusCanceled,
		AgentType: task.AgentType,
		Report:    report,
		Result:    result,
	}, nil
}

type cancellationFenceError struct {
	err error
}

func (e *cancellationFenceError) Error() string {
	return "request worker cancellation: " + e.err.Error()
}
func (e *cancellationFenceError) Unwrap() error { return e.err }

// Fencing survives caller cancellation but retains the release deadline.
func cancellationFenceContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(defaultRunStopReleaseTimeout)
	if callerDeadline, ok := ctx.Deadline(); ok && callerDeadline.Before(deadline) {
		deadline = callerDeadline
	}
	return context.WithDeadline(context.WithoutCancel(ctx), deadline)
}

// workerReleaseContext limits the wait for a stopped worker to exit, unless the
// caller already does.
func workerReleaseContext(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, limit)
}

func isWorkerReleaseTimeout(ctx context.Context, err error) bool {
	var fenceError *cancellationFenceError
	if errors.As(err, &fenceError) {
		return false
	}
	return errors.Is(err, errWorkerReleaseTimeout) || (errors.Is(err, context.DeadlineExceeded) && ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded))
}

func (s *CancelService) reports() ChangeReportDeps {
	if s == nil {
		return ChangeReportDeps{}
	}
	return s.Reports
}

func (s *CancelService) reject(ctx context.Context, code policycode.Code, data map[string]any) error {
	var formatter *guidance.StaticRejectFormatter
	var refs JobNamer
	if s != nil {
		formatter, refs = s.Reject, s.Names
	}
	return toolrejection.FormatDecisionReject(ctx, code, withResultRef(ctx, refs, data), formatter)
}

func cancellationChanges(report api.WorkerChangeReport) string {
	if len(report.ChangedPaths) > 0 {
		return fmt.Sprintf(" — %d path(s) changed since leg start", len(report.ChangedPaths))
	}
	if report.WorkspaceDirty {
		return " — workspace dirty (paths unknown)"
	}
	return " — no verified file changes"
}

func cancellationSummary(task api.WorkerTask, reason string, report api.WorkerChangeReport) string {
	agent := strings.TrimSpace(task.AgentType)
	if agent == "" {
		agent = "worker"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s canceled", agent)
	b.WriteString(cancellationChanges(report))
	if r := strings.TrimSpace(reason); r != "" {
		fmt.Fprintf(&b, " (%s)", r)
	}
	return b.String()
}
