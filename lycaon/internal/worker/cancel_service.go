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
	OnJobRetired func(ctx context.Context, childSessionID, jobID string)
}

// CancelJob is a person's stop from the worker pane: it fences at once with
// no model call.
func (s *CancelService) CancelJob(ctx context.Context, jobID, reason string) (api.WorkerCancelResult, error) {
	jobID = strings.TrimSpace(jobID)
	if s == nil || s.Queue == nil || s.Tasks == nil {
		return api.WorkerCancelResult{}, fmt.Errorf("worker cancel not configured")
	}
	task, ok, err := s.Tasks.ReadTask(ctx, jobID)
	if err != nil {
		return api.WorkerCancelResult{}, err
	}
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
	task, ok, err := s.Tasks.ReadTask(ctx, jobID)
	if err != nil {
		return api.WorkerCancelResult{}, err
	}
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
	return s.abortProjectTasks(ctx, projectID, reason, func(task api.WorkerTask) bool {
		return projectroot.WorkerTaskBindsRoot(task, detached, projectRoots)
	})
}

// AbortWorkersForProject immediately aborts every in-flight job of a project.
func (s *CancelService) AbortWorkersForProject(ctx context.Context, projectID, reason string) error {
	projectID = strings.TrimSpace(projectID)
	if s == nil || s.Tasks == nil || s.Queue == nil || projectID == "" {
		return nil
	}
	return s.abortProjectTasks(ctx, projectID, reason, func(api.WorkerTask) bool { return true })
}

func (s *CancelService) abortProjectTasks(ctx context.Context, projectID, reason string, selects func(api.WorkerTask) bool) error {
	fenceCtx, cancel := cancellationFenceContext(ctx)
	defer cancel()
	tasks, err := s.Tasks.List(fenceCtx, projectID, api.WorkerStatusUnsettledValues()...)
	if err != nil {
		return err
	}
	var selected []api.WorkerTask
	for _, task := range tasks {
		if selects(task) {
			selected = append(selected, task)
		}
	}
	cancelErr := requestWorkerCancellations(ctx, s.Queue, selected)
	for _, task := range selected {
		// The caller looks again and names a worker that has not exited by then.
		releaseCtx, release := workerReleaseContext(ctx, defaultRunStopReleaseTimeout)
		cancelErr = errors.Join(cancelErr, s.abortTask(releaseCtx, task, reason))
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
	cancelErr := requestWorkerCancellations(ctx, s.Queue, tasks)
	for _, task := range tasks {
		cancelErr = errors.Join(cancelErr, s.abortTask(ctx, task, reason))
	}
	return cancelErr
}

func (s *CancelService) abortTask(ctx context.Context, task api.WorkerTask, reason string) error {
	_, err := s.cancelTask(ctx, &task, strings.TrimSpace(task.ParentSessionID), reason, CancelImmediate)
	var reject *toolrejection.ToolReject
	if err == nil || errors.As(err, &reject) && reject.Code == policycode.WorkerCancelTerminal {
		return nil
	}
	return fmt.Errorf("cancel worker %s: %w", task.ID, err)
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
			if current, ok, readErr := s.Tasks.ReadTask(context.WithoutCancel(ctx), jobID); readErr != nil {
				return api.WorkerCancelResult{}, readErr
			} else if ok {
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
	current, ok, err := s.Tasks.ReadTask(settleCtx, jobID)
	if err != nil {
		return api.WorkerCancelResult{}, err
	}
	if ok {
		task = current
	}
	// A task a concurrent stop already canceled still gets this stop's transcript record.
	if task.Status.IsTerminal() && task.Status != api.WorkerStatusCanceled {
		return api.WorkerCancelResult{}, s.reject(ctx, policycode.WorkerCancelTerminal, map[string]any{"job_id": jobID, "status": string(task.Status)})
	}
	result := hostCancellationResult(settleCtx, *task, s.reports())
	if err := s.Queue.FinishCanceled(settleCtx, jobID, reason, &result); err != nil {
		return api.WorkerCancelResult{}, err
	}
	if s.OnJobRetired != nil {
		s.OnJobRetired(settleCtx, task.ChildSessionID, jobID)
	}
	if s.Cancellations != nil && sessionID != "" {
		if err := s.Cancellations.Append(settleCtx, sessionID, workeroutcomes.CancellationInput{
			JobID:          jobID,
			AgentType:      task.AgentType,
			ChildSessionID: task.ChildSessionID,
			Reason:         reason,
			Report:         *result.ChangeReport,
			Result:         result,
		}); err != nil {
			return api.WorkerCancelResult{}, err
		}
		s.Events.Terminal(settleCtx, sessionID, jobID)
	}
	got, ok, err := s.Tasks.ReadTask(settleCtx, jobID)
	if err != nil {
		return api.WorkerCancelResult{}, err
	}
	if !ok {
		return api.WorkerCancelResult{}, fmt.Errorf("job not found after cancel: %s", jobID)
	}
	return api.WorkerCancelResult{
		JobID:     got.ID,
		Status:    got.Status,
		AgentType: got.AgentType,
		Report:    *result.ChangeReport,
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
	return toolrejection.FormatDecisionReject(code, withResultRef(ctx, refs, data), formatter)
}

func cancellationSummary(task api.WorkerTask, reason string, report api.WorkerChangeReport) string {
	agent := strings.TrimSpace(task.AgentType)
	if agent == "" {
		agent = "worker"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s canceled", agent)
	if len(report.ChangedPaths) > 0 {
		fmt.Fprintf(&b, " — %d path(s) changed since leg start", len(report.ChangedPaths))
	} else if report.WorkspaceDirty {
		b.WriteString(" — workspace dirty (paths unknown)")
	} else {
		b.WriteString(" — no verified file changes")
	}
	if r := strings.TrimSpace(reason); r != "" {
		fmt.Fprintf(&b, " (%s)", r)
	}
	return b.String()
}
