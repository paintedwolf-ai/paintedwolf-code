package worker

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/lycaon/lycaon/pkg/api"
)

var workerPollerLog = observability.LazyComponent("worker_poller")

const (
	workerTerminalRetryMin      = 100 * time.Millisecond
	workerTerminalRetryMax      = 5 * time.Second
	workerTerminalRetryAttempts = 6
	workerOutcomeDeliveryLimit  = 2 * time.Minute
)

// OutcomeProjection projects terminal worker effects before acknowledgement.
type OutcomeProjection interface {
	OnWorkerComplete(ctx context.Context, jobID string, result api.WorkerResult) error
	OnWorkerFailed(ctx context.Context, jobID string, err error) error
}

type OutcomeRecorder interface {
	OutcomeProjection
	OnOutcomeDelivered(ctx context.Context, task api.WorkerTask)
}

// LocalWorkerPoller executes local worker jobs.
type LocalWorkerPoller struct {
	Queue               WorkerQueue
	Tasks               WorkerTasks
	Executor            WorkerExecutor
	Outcomes            *OutcomeDelivery
	InstanceID          string
	MaintenanceInterval time.Duration
	// Quiet raises notices for working rounds without recent progress.
	Quiet *QuietRounds
	// Blocked raises notices for waiting jobs whose prerequisite cannot be met.
	Blocked *BlockedPrerequisites
	// Parked hears of a job once it is parked, so an instruction stored
	// before that wakes it.
	Parked func(ctx context.Context, jobID string) error
	// terminalRetryMin is the first wait before a terminal write retries.
	terminalRetryMin time.Duration
	sem              chan struct{}
	capacityWake     chan struct{}
	inflight         sync.WaitGroup
	cancelMu         sync.Mutex
	cancels          map[string]*pollerExecution
	abortReasons     map[string]bgprocess.TerminationReason
}

type pollerExecution struct {
	claimToken    string
	cancel        context.CancelCauseFunc
	done          chan struct{}
	mu            sync.Mutex
	exited        bool
	inlineWaiters int
	inlineJoined  bool
	timedOut      bool
}

var errWorkerReleaseTimeout = fmt.Errorf("%w: worker execution did not exit before release deadline", context.DeadlineExceeded)

func (e *pollerExecution) join(ctx context.Context) error {
	e.cancel(context.Canceled)
	select {
	case <-e.done:
		return nil
	default:
	}
	e.mu.Lock()
	if err := e.joinWaitErrLocked(ctx); err != nil {
		e.mu.Unlock()
		return err
	}
	if e.exited {
		e.mu.Unlock()
		<-e.done
		return nil
	}
	e.inlineWaiters++
	e.mu.Unlock()

	select {
	case <-e.done:
		return nil
	case <-ctx.Done():
		e.mu.Lock()
		if !e.exited {
			e.inlineWaiters--
			err := e.recordReleaseErrLocked(ctx.Err())
			e.mu.Unlock()
			return err
		}
		e.mu.Unlock()
		<-e.done
		return nil
	}
}

func (e *pollerExecution) joinWaitErrLocked(ctx context.Context) error {
	if e.timedOut {
		return errWorkerReleaseTimeout
	}
	if err := ctx.Err(); err != nil {
		return e.recordReleaseErrLocked(err)
	}
	return nil
}

func (e *pollerExecution) recordReleaseErrLocked(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		e.timedOut = true
		return errWorkerReleaseTimeout
	}
	return err
}

func (e *pollerExecution) claimInlineJoin() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.exited = true
	if e.inlineWaiters > 0 {
		e.inlineJoined = true
	}
	return e.inlineJoined
}

// NewLocalWorkerPoller builds a poller with bounded concurrency.
func NewLocalWorkerPoller(queue WorkerQueue, tasks WorkerTasks, executor WorkerExecutor, cfg WorkersConfig, outcomes OutcomeRecorder) *LocalWorkerPoller {
	n := cfg.Poller.MaxConcurrency
	if n <= 0 {
		n = 4
	}
	interval := cfg.MaintenanceInterval()
	poller := &LocalWorkerPoller{
		Queue:               queue,
		Tasks:               tasks,
		Executor:            executor,
		Outcomes:            NewOutcomeDelivery(queue, tasks, outcomes),
		InstanceID:          ResolveInstanceID(cfg),
		MaintenanceInterval: interval,
		terminalRetryMin:    workerTerminalRetryMin,
		sem:                 make(chan struct{}, n),
		capacityWake:        make(chan struct{}, 1),
		cancels:             make(map[string]*pollerExecution),
	}
	setQueueActiveExecution(queue, poller.HasActiveExecution)
	return poller
}

// Run claims signaled work and delivers committed outcomes. Maintenance recovers
// what an earlier process or a failed delivery left behind.
func (p *LocalWorkerPoller) Run(ctx context.Context) error {
	if p.Queue == nil || p.Tasks == nil || p.Executor == nil || p.Outcomes == nil || p.Outcomes.recorder == nil {
		return errors.New("local worker poller: queue, tasks, executor, and outcome recorder required")
	}
	if err := p.maintain(ctx); err != nil {
		workerPollerLog.Warn("worker queue maintenance failed", "error", err)
	}
	// Delivery has its own goroutine, so a slow one does not hold back claims.
	var delivering sync.WaitGroup
	defer delivering.Wait()
	var wakes QueueWakes
	if source, ok := p.Queue.(WakeSource); ok {
		wakes = source.Wakes()
		deliverCtx := ctx
		delivering.Go(func() { p.Outcomes.deliverCommitted(deliverCtx, wakes.Outcomes) })
	}
	p.claimAvailable(ctx)
	interval := p.MaintenanceInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	tick := workcount.StartPeriodic("worker.LocalWorkerPoller.Run", interval)
	defer tick.Stop()
	ctx = tick.Context(ctx)
	// An idle round runs queue maintenance and one claim attempt: nine reads
	// and the wait-lease expiry.
	tick.DeclareStatements(9)

	for {
		select {
		case <-ctx.Done():
			p.inflight.Wait()
			return ctx.Err()
		case <-wakes.Runnable:
			p.claimAvailable(ctx)
		case <-p.capacityWake:
			p.claimAvailable(ctx)
		case <-ticker.C:
			tick.Wake()
			if err := p.maintain(ctx); err != nil {
				workerPollerLog.Warn("worker queue maintenance failed", "error", err)
			}
			p.claimAvailable(ctx)
		}
	}
}

func (p *LocalWorkerPoller) maintain(ctx context.Context) error {
	// Renew live claims before the expiry sweep after scheduling pauses.
	p.renewActiveClaims(ctx)
	if err := p.Outcomes.DeliverPending(ctx); err != nil {
		workerPollerLog.Warn("worker outcome delivery failed", "error", err)
	}
	if _, err := p.Queue.ResumeReadyWaits(ctx); err != nil {
		return fmt.Errorf("resume ready waits: %w", err)
	}
	recovered, err := p.Queue.RecoverExpiredClaims(ctx)
	p.fanOutRecovered(ctx, recovered)
	p.Quiet.Check(ctx)
	p.Blocked.Check(ctx)
	return err
}

func (p *LocalWorkerPoller) claimAvailable(ctx context.Context) {
	for {
		// Acquire capacity before starting the claim lease.
		select {
		case p.sem <- struct{}{}:
		default:
			return
		}
		task, err := p.Queue.ClaimNext(ctx, ClaimRequest{
			ClaimedBy:       p.InstanceID,
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		if err != nil {
			<-p.sem
			if !errors.Is(err, ErrNoPendingJobs) && !errors.Is(err, ErrMaxWorkers) && !errors.Is(err, lifecycle.ErrStopping) && ctx.Err() == nil {
				workerPollerLog.Warn("worker claim deferred", "error", err)
			}
			return
		}
		execCtx, execution := p.registerExecution(ctx, task)
		p.inflight.Add(1)
		go func(t *api.WorkerTask, runCtx context.Context, registered *pollerExecution) {
			defer p.inflight.Done()
			defer func() {
				<-p.sem
				p.notifyCapacity()
			}()
			p.execute(runCtx, t)
			p.unregisterExecution(t.ID, registered)
			close(registered.done)
		}(task, execCtx, execution)
	}
}

func (p *LocalWorkerPoller) notifyCapacity() {
	select {
	case p.capacityWake <- struct{}{}:
	default:
	}
}

// Abort joins active execution and releases the task's retained runtime.
func (p *LocalWorkerPoller) Abort(ctx context.Context, taskID string) error {
	reason := bgprocess.TerminationReasonFromContext(ctx, bgprocess.TerminationWorkerCancelled)
	ctx = bgprocess.WithTerminationReason(ctx, reason)
	key := strings.TrimSpace(taskID)
	p.cancelMu.Lock()
	if p.abortReasons == nil {
		p.abortReasons = make(map[string]bgprocess.TerminationReason)
	}
	if existing := p.abortReasons[key]; existing == "" {
		p.abortReasons[key] = reason
	}
	execution := p.cancels[key]
	p.cancelMu.Unlock()
	if execution != nil {
		if err := execution.join(ctx); err != nil {
			return err
		}
	}
	task, found, err := p.Tasks.ReadTask(context.WithoutCancel(ctx), taskID)
	if err != nil {
		return fmt.Errorf("read worker job %s to release its runtime: %w", taskID, err)
	}
	if found {
		if p.Executor == nil {
			return fmt.Errorf("worker executor not configured")
		}
		return p.Executor.AbortWorkerRuntime(context.WithoutCancel(ctx), *task)
	}
	return nil
}

// HasActiveExecution reports whether a local worker goroutine is still active for taskID.
func (p *LocalWorkerPoller) HasActiveExecution(taskID string) bool {
	if p == nil {
		return false
	}
	p.cancelMu.Lock()
	execution := p.cancels[strings.TrimSpace(taskID)]
	p.cancelMu.Unlock()
	return execution != nil
}

func (p *LocalWorkerPoller) activeExecutionForClaim(taskID, claimToken string) *pollerExecution {
	p.cancelMu.Lock()
	defer p.cancelMu.Unlock()
	execution := p.cancels[strings.TrimSpace(taskID)]
	if execution == nil || execution.claimToken != claimToken {
		return nil
	}
	return execution
}

// stopState reads a claimed job's stop. A failed read decides nothing: the
// claim's own writes refuse a job that is fenced or may not be repeated.
func (p *LocalWorkerPoller) stopState(ctx context.Context, jobID string) jobStopState {
	state, err := readJobStopState(ctx, p.Queue, p.Tasks, jobID)
	if err != nil {
		workerPollerLog.Warn("worker stop was not read", "job_id", jobID, "error", err)
	}
	return state
}

func (p *LocalWorkerPoller) registerExecution(parent context.Context, task *api.WorkerTask) (context.Context, *pollerExecution) {
	ctx, cancel := context.WithCancelCause(parent)
	execution := &pollerExecution{claimToken: task.ClaimToken, cancel: cancel, done: make(chan struct{})}
	p.cancelMu.Lock()
	if previous := p.cancels[task.ID]; previous != nil {
		previous.cancel(context.Canceled)
	}
	p.cancels[task.ID] = execution
	p.cancelMu.Unlock()
	return ctx, execution
}

func (p *LocalWorkerPoller) renewActiveClaims(ctx context.Context) {
	type activeClaim struct {
		id        string
		token     string
		execution *pollerExecution
	}
	p.cancelMu.Lock()
	claims := make([]activeClaim, 0, len(p.cancels))
	for id, execution := range p.cancels {
		claims = append(claims, activeClaim{id: id, token: execution.claimToken, execution: execution})
	}
	p.cancelMu.Unlock()
	for _, claim := range claims {
		renewed, err := p.Queue.RenewClaim(ctx, claim.id, claim.token)
		if err != nil || !renewed {
			if p.stopState(ctx, claim.id).fenced {
				claim.execution.cancel(context.Canceled)
			} else {
				claim.execution.cancel(ErrClaimLost)
			}
		}
	}
}

func (p *LocalWorkerPoller) unregisterExecution(taskID string, execution *pollerExecution) {
	p.cancelMu.Lock()
	if p.cancels[taskID] == execution {
		delete(p.cancels, taskID)
	}
	p.cancelMu.Unlock()
	execution.cancel(nil)
}

// fanOutRecovered publishes terminal effects for expired claims.
func (p *LocalWorkerPoller) fanOutRecovered(ctx context.Context, recovered []api.WorkerTask) {
	for i := range recovered {
		p.publishCommittedOutcome(ctx, recovered[i].ID)
	}
}

func (p *LocalWorkerPoller) execute(parentCtx context.Context, task *api.WorkerTask) {
	defer p.recoverExecute(parentCtx, task)
	// A missing token cannot sustain the execution lease.
	if task.ClaimToken == "" {
		workerPollerLog.Warn("worker claimed without a lease token", "job_id", task.ID)
		return
	}
	if errors.Is(context.Cause(parentCtx), context.Canceled) || errors.Is(context.Cause(parentCtx), lifecycle.ErrStopping) {
		settleCtx, cancel := terminalOutcomeContext(parentCtx)
		defer cancel()
		p.settleCancellation(settleCtx, task, nil)
		return
	}
	renewed, err := p.Queue.RenewClaim(parentCtx, task.ID, task.ClaimToken)
	if err != nil || !renewed {
		if p.stopState(parentCtx, task.ID).stopped {
			settleCtx, cancel := terminalOutcomeContext(parentCtx)
			defer cancel()
			p.settleCancellation(settleCtx, task, nil)
			return
		}
		if err == nil {
			err = ErrClaimLost
		}
		settleCtx, cancel := terminalOutcomeContext(parentCtx)
		defer cancel()
		p.failRound(settleCtx, task, terminalFailure, err)
		return
	}
	execCtx, stopHeartbeat := p.workerClaimContext(parentCtx, task)
	defer stopHeartbeat()

	projectDir := task.WorkspacePath
	run := RunContextForTask(*task, projectDir)

	workerPollerLog.Info("worker execute start",
		"job_id", task.ID,
		"parent_session_id", task.ParentSessionID,
		"agent_type", task.AgentType,
		"project_dir", projectDir,
	)
	result, err := p.Executor.Execute(execCtx, *task, run)
	if cause := context.Cause(execCtx); errors.Is(cause, ErrClaimLost) || errors.Is(cause, context.Canceled) || errors.Is(cause, lifecycle.ErrStopping) {
		err = cause
	}
	stop := p.stopState(parentCtx, task.ID)
	// A delivery that overtook its stop still commits. A stopped worker whose turn failed is not started again.
	if errors.Is(err, context.Canceled) || errors.Is(err, lifecycle.ErrStopping) || (err == nil && result.Status == string(api.WorkerStatusCanceled)) || stop.fenced || (err != nil && stop.stopped) {
		settleCtx, cancel := terminalOutcomeContext(parentCtx)
		defer cancel()
		var report *api.WorkerResult
		if err == nil && result.Status == string(api.WorkerStatusCanceled) {
			report = &result
		}
		p.settleCancellation(settleCtx, task, report)
		return
	}
	if err != nil {
		workerPollerLog.Warn("worker execute failed", "job_id", task.ID, "agent_type", task.AgentType, "err", err)
		settleCtx, cancel := terminalOutcomeContext(parentCtx)
		defer cancel()
		if workerAttemptRetryable(task, err) {
			if won, _ := p.commitTerminal(settleCtx, task, terminalAttemptRetry, func() (bool, error) { return p.Queue.Retry(settleCtx, task, err) }); won {
				workerPollerLog.Info("worker attempt returned to queue", "job_id", task.ID, "agent_type", task.AgentType, "attempt", task.Attempt)
			}
			return
		}
		p.failRound(settleCtx, task, terminalFailure, err)
		return
	}
	if strings.TrimSpace(result.Status) == string(api.WorkerStatusWaiting) {
		if won, parkErr := p.Queue.Park(parentCtx, task); parkErr != nil || !won {
			if errors.Is(parkErr, lifecycle.ErrStopping) || p.stopState(parentCtx, task.ID).stopped {
				settleCtx, cancel := terminalOutcomeContext(parentCtx)
				defer cancel()
				p.settleCancellation(settleCtx, task, nil)
			} else {
				workerPollerLog.Warn("worker wait park failed", "job_id", task.ID, "error", parkErr)
			}
			return
		}
		if p.Parked != nil {
			if err := p.Parked(parentCtx, task.ID); err != nil {
				workerPollerLog.Warn("parked worker instruction check failed", "job_id", task.ID, "error", err)
			}
		}
		return
	}
	settleCtx, cancel := terminalOutcomeContext(parentCtx)
	defer cancel()
	won, commitErr := p.commitTerminal(settleCtx, task, terminalCompletion, func() (bool, error) {
		return p.Queue.Complete(settleCtx, task, result)
	})
	if !won {
		if commitErr == nil || errors.Is(commitErr, lifecycle.ErrStopping) {
			return
		}
		workerPollerLog.Warn("worker completion commit failed; transitioning terminal outcome",
			"job_id", task.ID, "agent_type", task.AgentType, "error", commitErr)
		failCtx, cancelFail := terminalOutcomeContext(parentCtx)
		defer cancelFail()
		if workerAttemptRetryable(task, commitErr) {
			if retryWon, _ := p.commitTerminal(failCtx, task, terminalCompletionRetry, func() (bool, error) {
				return p.Queue.Retry(failCtx, task, commitErr)
			}); retryWon {
				workerPollerLog.Info("worker attempt returned to queue after completion failure",
					"job_id", task.ID, "agent_type", task.AgentType, "attempt", task.Attempt)
			}
			return
		}
		p.failRound(failCtx, task, terminalCompletionFailure, commitErr)
		return
	}
	workerPollerLog.Info("worker execute complete",
		"job_id", task.ID,
		"agent_type", task.AgentType,
		"status", result.Status,
	)
	p.publishCommittedOutcome(settleCtx, task.ID)
}

// Cancellation releases retained runtime after execution exits and before workspace cleanup.
func (p *LocalWorkerPoller) settleCancellation(ctx context.Context, task *api.WorkerTask, result *api.WorkerResult) {
	p.cancelMu.Lock()
	abortReason := p.abortReasons[strings.TrimSpace(task.ID)]
	p.cancelMu.Unlock()
	if abortReason == "" {
		abortReason = bgprocess.TerminationWorkerCancelled
	}
	ctx = bgprocess.WithTerminationReason(ctx, abortReason)
	// An active Abort call that is still waiting on this execution owns inline runtime release and settlement.
	if execution := p.activeExecutionForClaim(task.ID, task.ClaimToken); execution != nil && execution.claimInlineJoin() && p.stopState(ctx, task.ID).fenced {
		return
	}
	// Only the current cancellation owner releases runtime and records the result.
	if won, _ := p.commitTerminal(ctx, task, terminalCancellationIntent, func() (bool, error) {
		return p.claimCancellationSettlement(ctx, task)
	}); !won {
		return
	}
	current, ok, err := readTaskForStop(ctx, p.Tasks, task.ID)
	if err != nil {
		workerPollerLog.Warn("worker cancellation runtime release deferred", "job_id", task.ID, "error", err)
		return
	}
	if !ok {
		return
	}
	if err := p.Executor.AbortWorkerRuntime(ctx, *stoppableTaskView(current)); err != nil {
		workerPollerLog.Warn("worker cancellation runtime release failed", "job_id", task.ID, "error", err)
		return
	}
	if won, _ := p.commitTerminal(ctx, task, terminalCancellation, func() (bool, error) {
		err := p.Queue.FinishCanceled(ctx, task.ID, result)
		return err == nil, err
	}); won {
		p.publishCommittedOutcome(ctx, task.ID)
	}
}

func (p *LocalWorkerPoller) claimCancellationSettlement(ctx context.Context, task *api.WorkerTask) (bool, error) {
	won, err := p.Queue.RequestClaimCancellation(ctx, task)
	if err != nil || won {
		return won, err
	}
	cur, ok, err := readTaskForStop(ctx, p.Tasks, task.ID)
	if err != nil || !ok {
		return false, err
	}
	return cur.Status == api.WorkerStatusRunning && cur.ClaimToken == task.ClaimToken && p.stopState(ctx, task.ID).fenced, nil
}

// terminalAction names the terminal write commitTerminal retries; it labels logs.
type terminalAction string

const (
	terminalFailure            terminalAction = "failure"
	terminalAttemptRetry       terminalAction = "attempt retry"
	terminalCompletion         terminalAction = "completion"
	terminalCompletionRetry    terminalAction = "completion retry"
	terminalCompletionFailure  terminalAction = "completion failure"
	terminalCancellationIntent terminalAction = "cancellation intent"
	terminalCancellation       terminalAction = "cancellation"
)

// cancels reports an action that itself settles a cancellation, so a lost
// race needs no second cancellation settle.
func (a terminalAction) cancels() bool {
	return a == terminalCancellationIntent || a == terminalCancellation
}

func (p *LocalWorkerPoller) commitTerminal(
	ctx context.Context,
	task *api.WorkerTask,
	action terminalAction,
	commit func() (bool, error),
) (bool, error) {
	delay := p.terminalRetryMin
	var lastErr error
	for attempt := 1; attempt <= workerTerminalRetryAttempts; attempt++ {
		won, err := commit()
		if errors.Is(err, lifecycle.ErrStopping) {
			p.settleCancellation(ctx, task, nil)
			return false, err
		}
		if err == nil {
			if !won && !action.cancels() && p.stopState(ctx, task.ID).stopped {
				p.settleCancellation(ctx, task, nil)
			}
			return won, nil
		}
		lastErr = err
		if attempt == workerTerminalRetryAttempts {
			workerPollerLog.Warn("worker terminal persistence retries exhausted",
				"job_id", task.ID, "agent_type", task.AgentType, "error", err,
				"action", action, "attempts", attempt)
			return false, err
		}
		workerPollerLog.Warn("worker terminal persistence failed; retrying",
			"job_id", task.ID, "agent_type", task.AgentType, "error", err,
			"action", action, "attempt", attempt, "retry_in", delay)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return false, ctx.Err()
		case <-timer.C:
		}
		if delay < workerTerminalRetryMax {
			delay *= 2
			if delay > workerTerminalRetryMax {
				delay = workerTerminalRetryMax
			}
		}
	}
	return false, lastErr
}

func (p *LocalWorkerPoller) workerClaimContext(parent context.Context, task *api.WorkerTask) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(workerClaimLease / 3)
		defer ticker.Stop()
		tick := workcount.StartPeriodic("worker.LocalWorkerPoller.workerClaimContext", workerClaimLease/3)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				tick.Wake()
				renewed, err := p.Queue.RenewClaim(ctx, task.ID, task.ClaimToken)
				if err != nil || !renewed {
					if p.stopState(ctx, task.ID).fenced {
						cancel(context.Canceled)
					} else {
						cancel(ErrClaimLost)
					}
					return
				}
			}
		}
	}()
	return ctx, func() {
		cancel(nil)
		<-done
	}
}

// recoverExecute confines an executor panic to its worker job.
func (p *LocalWorkerPoller) recoverExecute(ctx context.Context, task *api.WorkerTask) {
	r := recover()
	if r == nil {
		return
	}
	err := fmt.Errorf("worker execute panicked: %v", r)
	workerPollerLog.Warn("worker execute panicked",
		"job_id", task.ID,
		"agent_type", task.AgentType,
		"panic", fmt.Sprintf("%v", r),
		"stack", string(debug.Stack()),
	)
	settleCtx, cancel := terminalOutcomeContext(ctx)
	defer cancel()
	if p.stopState(settleCtx, task.ID).stopped {
		p.settleCancellation(settleCtx, task, nil)
		return
	}
	if cur, ok := p.Tasks.Get(task.ID); !ok || cur.Status == api.WorkerStatusRunning {
		p.failRound(settleCtx, task, terminalFailure, err)
	}
}

// failRound ends the round's background programs, so that they cannot write
// while its files are saved, and records the failure. When they cannot be ended
// the claim is left to expire, and recovery settles the job.
func (p *LocalWorkerPoller) failRound(ctx context.Context, task *api.WorkerTask, action terminalAction, cause error) {
	releaseCtx := bgprocess.WithTerminationReason(ctx, bgprocess.TerminationWorkerCompleted)
	if err := p.Executor.AbortWorkerRuntime(releaseCtx, *task); err != nil {
		workerPollerLog.Warn("failed worker runtime release deferred", "job_id", task.ID, "error", err)
		return
	}
	if won, _ := p.commitTerminal(ctx, task, action, func() (bool, error) {
		return p.Queue.Fail(ctx, task, cause)
	}); won {
		p.publishCommittedOutcome(ctx, task.ID)
	}
}

func terminalOutcomeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), workerOutcomeDeliveryLimit)
}

func (p *LocalWorkerPoller) publishCommittedOutcome(ctx context.Context, jobID string) {
	task, ok := p.Tasks.Get(jobID)
	if !ok || task == nil {
		workerPollerLog.Warn("committed worker outcome missing", "job_id", jobID)
		return
	}
	if err := p.Outcomes.deliver(ctx, *task); err != nil {
		workerPollerLog.Warn("worker terminal outcome failed", "job_id", jobID, "error", err)
	}
}
