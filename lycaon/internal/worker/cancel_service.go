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
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// CancelMode selects whether a worker receives a closeout report opportunity.
type CancelMode int

const (
	// CancelGraceful stops the tool loop and runs worker cancellation closeout.
	CancelGraceful CancelMode = iota
	// CancelImmediate aborts in-flight execution with a host-only envelope (stop button / shutdown).
	CancelImmediate
)

// CancelService cancels coordinator-spawned workers and returns a change report.
type CancelRegistration interface {
	Register(string, string, string) error
}
type CancelService struct {
	Graceful      CancelRegistration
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

// CancelJob is a person's stop from the worker pane: it fences at once with
// no model call.
func (s *CancelService) CancelJob(ctx context.Context, jobID, reason string) (api.WorkerCancelResult, error) {
	jobID = strings.TrimSpace(jobID)
	if s == nil || s.Queue == nil || s.Tasks == nil {
		return api.WorkerCancelResult{}, fmt.Errorf("worker cancel not configured")
	}
	task, ok := s.Tasks.Get(jobID)
	if !ok {
		return api.WorkerCancelResult{}, s.reject(ctx, policycode.WorkerCancelNotFound, map[string]any{"job_id": jobID})
	}
	return s.cancelTask(ctx, task, strings.TrimSpace(task.ParentSessionID), reason, CancelImmediate)
}

// CancelForSession cancels jobID when it belongs to sessionID (coordinator worker_cancel tool).
func (s *CancelService) CancelForSession(ctx context.Context, sessionID, jobID, reason string) (api.WorkerCancelResult, error) {
	sessionID = strings.TrimSpace(sessionID)
	jobID = strings.TrimSpace(jobID)
	if s == nil || s.Queue == nil || s.Tasks == nil {
		return api.WorkerCancelResult{}, fmt.Errorf("worker cancel not configured")
	}
	task, ok := s.Tasks.Get(jobID)
	if !ok {
		return api.WorkerCancelResult{}, s.reject(ctx, policycode.WorkerCancelNotFound, map[string]any{"job_id": jobID})
	}
	if strings.TrimSpace(task.ParentSessionID) != sessionID {
		return api.WorkerCancelResult{}, s.reject(ctx, policycode.WorkerCancelSessionMismatch, map[string]any{"job_id": jobID})
	}
	return s.cancelTask(ctx, task, sessionID, reason, CancelGraceful)
}

// AbortWorkersForRoot immediately aborts in-flight jobs whose sandbox includes rootID.
func (s *CancelService) AbortWorkersForRoot(ctx context.Context, projectID, rootID string, projectRoots []projectroot.RootRef, reason string) error {
	if s == nil || s.Queue == nil || s.Tasks == nil {
		return nil
	}
	projectID = strings.TrimSpace(projectID)
	rootID = strings.TrimSpace(rootID)
	if projectID == "" || rootID == "" {
		return nil
	}
	detached, ok := projectroot.RootRefByID(projectRoots, rootID)
	if !ok {
		return nil
	}
	fenceCtx, cancel := cancellationFenceContext(ctx)
	defer cancel()
	tasks, err := s.Tasks.List(fenceCtx, projectID,
		api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting, api.WorkerStatusHeld)
	if err != nil {
		return err
	}
	var selected []api.WorkerTask
	for _, task := range tasks {
		if projectroot.WorkerTaskBindsRoot(task, detached, projectRoots) {
			selected = append(selected, task)
		}
	}
	return s.abortTasks(ctx, selected, reason)
}

// AbortAllWorkers immediately aborts every active job, including parked waits (session stop / shutdown).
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
		api.WorkerStatusPending,
		api.WorkerStatusRunning,
		api.WorkerStatusWaiting,
		api.WorkerStatusHeld,
	)
	if err != nil {
		return err
	}
	return s.abortTasks(ctx, tasks, reason)
}

func (s *CancelService) abortTasks(ctx context.Context, tasks []api.WorkerTask, reason string) error {
	cancelErr := requestWorkerCancellations(ctx, s.Queue, tasks)
	for _, task := range tasks {
		if _, err := s.cancelTask(ctx, &task, strings.TrimSpace(task.ParentSessionID), reason, CancelImmediate); err != nil {
			var reject *toolrejection.ToolReject
			if errors.As(err, &reject) && reject.Code == policycode.WorkerCancelTerminal {
				continue
			}
			cancelErr = errors.Join(cancelErr, fmt.Errorf("cancel worker %s: %w", task.ID, err))
		}
	}
	return cancelErr
}

// requestWorkerCancellations fences the whole batch before waiting for any one
// worker to exit.
func requestWorkerCancellations(ctx context.Context, queue WorkerQueue, tasks []api.WorkerTask) error {
	fenceCtx, cancel := cancellationFenceContext(ctx)
	defer cancel()
	var errs []error
	for _, task := range tasks {
		if _, err := queue.RequestCancellation(fenceCtx, task.ID); err != nil {
			errs = append(errs, fmt.Errorf("fence worker %s cancellation: %w", task.ID, err))
		}
	}
	return errors.Join(errs...)
}

func (s *CancelService) cancelTask(ctx context.Context, task *api.WorkerTask, sessionID, reason string, mode CancelMode) (api.WorkerCancelResult, error) {
	if task == nil {
		return api.WorkerCancelResult{}, fmt.Errorf("task required")
	}
	jobID := strings.TrimSpace(task.ID)
	if task.Status.IsTerminal() {
		return api.WorkerCancelResult{}, s.reject(ctx, policycode.WorkerCancelTerminal, map[string]any{
			"job_id": jobID,
			"status": string(task.Status),
		})
	}

	if task.Status == api.WorkerStatusRunning && mode == CancelGraceful && strings.TrimSpace(task.ChildSessionID) != "" && s.Graceful != nil {
		return s.cancelRunningGraceful(ctx, task, sessionID, reason)
	}
	return s.cancelImmediate(ctx, task, sessionID, reason)
}

func (s *CancelService) cancelRunningGraceful(ctx context.Context, task *api.WorkerTask, sessionID, reason string) (api.WorkerCancelResult, error) {
	childSessionID := strings.TrimSpace(task.ChildSessionID)
	if err := s.Graceful.Register(childSessionID, task.ID, reason); err != nil {
		return s.cancelImmediate(ctx, task, sessionID, reason)
	}
	// The poller finalizes cancellation after the worker closeout.
	return api.WorkerCancelResult{
		JobID:     task.ID,
		Status:    task.Status,
		AgentType: task.AgentType,
		Report:    api.WorkerChangeReport{},
		Result:    api.WorkerResult{},
	}, nil
}

func (s *CancelService) cancelImmediate(ctx context.Context, task *api.WorkerTask, sessionID, reason string) (api.WorkerCancelResult, error) {
	jobID := strings.TrimSpace(task.ID)
	if err := s.Queue.StopExecution(ctx, jobID); err != nil {
		if isWorkerReleaseTimeout(ctx, err) {
			slog.WarnContext(ctx, "fenced worker did not exit within release timeout; poller will settle cancellation",
				"component", "worker", "job_id", jobID, "session_id", sessionID)
			if current, ok := s.Tasks.Get(jobID); ok {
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
	if current, ok := s.Tasks.Get(jobID); ok {
		task = current
	}
	// A task a concurrent stop already canceled still gets this stop's transcript record.
	if task.Status.IsTerminal() && task.Status != api.WorkerStatusCanceled {
		// If this non-terminal job settled and admitted a continuation round
		// while cancellation was racing with settlement, stop the worker row
		// and cancel the admitted round instead of leaving it runnable.
		if sq, ok := s.Queue.(*SQLQueue); ok {
			nextJobID, raced, raceErr := requestWorkerStopByJob(settleCtx, sq, jobID)
			if raceErr != nil {
				return api.WorkerCancelResult{}, raceErr
			}
			if raced {
				if nextJobID == "" {
					return api.WorkerCancelResult{
						JobID:     task.ID,
						Status:    task.Status,
						AgentType: task.AgentType,
					}, nil
				}
				if nextTask, found := s.Tasks.Get(nextJobID); found {
					return s.cancelImmediate(ctx, nextTask, sessionID, reason)
				}
			}
		}
		return api.WorkerCancelResult{}, s.reject(ctx, policycode.WorkerCancelTerminal, map[string]any{"job_id": jobID, "status": string(task.Status)})
	}
	result := hostCancellationResult(settleCtx, *task, reason, s.reports())
	if err := s.Queue.FinishCanceled(settleCtx, jobID, &result); err != nil {
		return api.WorkerCancelResult{}, err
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
	got, ok := s.Tasks.Get(jobID)
	if !ok {
		return api.WorkerCancelResult{}, fmt.Errorf("job not found after cancel: %s", jobID)
	}
	return api.WorkerCancelResult{
		JobID:     got.ID,
		Status:    got.Status,
		AgentType: got.AgentType,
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
	return toolrejection.FormatDecisionReject(code, WithResultRef(ctx, refs, data), formatter)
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
