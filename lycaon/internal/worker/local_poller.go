package worker

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/lycaon/lycaon/internal/workspace"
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
	// terminalRetryMin is the first wait before a terminal write retries.
	terminalRetryMin time.Duration
	sem              chan struct{}
	capacityWake     chan struct{}
	inflight         sync.WaitGroup
	maintaining      atomic.Bool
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
	interval := p.MaintenanceInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	unlabelled := ctx
	var asking sync.WaitGroup
	defer asking.Wait()
	asking.Go(func() { p.askAgain(unlabelled, interval) })
	var wakes QueueWakes
	if source, ok := p.Queue.(WakeSource); ok {
		wakes = source.Wakes()
		asking.Go(func() { p.Outcomes.deliverCommitted(unlabelled, wakes.Outcomes) })
	}
	p.startMaintenance(ctx)
	p.claimAvailable(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	tick := workcount.StartPeriodic("worker.LocalWorkerPoller.Run", interval)
	defer tick.Stop()
	ctx = tick.Context(ctx)
	// An idle round runs queue maintenance and one claim attempt: six reads.
	tick.DeclareStatements(6)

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
			p.startMaintenance(ctx)
			p.claimAvailable(ctx)
		}
	}
}

// askAgain asks for all that the store could not take or answer. It has a loop
// of its own: maintenance can wait for a worker's runtime to stop, and nothing
// that is held may wait with it.
func (p *LocalWorkerPoller) askAgain(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	tick := workcount.StartPeriodic("worker.LocalWorkerPoller.askAgain", interval)
	defer tick.Stop()
	ctx = tick.Context(ctx)
	// An idle round runs four reads and the wait-lease expiry.
	tick.DeclareStatements(5)
	for {
		if err := p.settlePending(ctx); err != nil && ctx.Err() == nil {
			workerPollerLog.Warn("worker outcomes and waits are asked for again", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tick.Wake()
		}
	}
}

// settlePending delivers outcomes that nobody acknowledged and ends the waits
// that are over.
func (p *LocalWorkerPoller) settlePending(ctx context.Context) error {
	delivered := p.Outcomes.DeliverPending(ctx)
	if _, err := p.Queue.ResumeReadyWaits(ctx); err != nil {
		return errors.Join(delivered, fmt.Errorf("resume ready waits: %w", err))
	}
	return delivered
}

// startMaintenance renews the live claims and runs one round of maintenance beside
// the claim loop: a round waits for the programs of the workers that it settles. While
// one still runs, no other is started.
func (p *LocalWorkerPoller) startMaintenance(ctx context.Context) {
	p.renewActiveClaims(ctx)
	if !p.maintaining.CompareAndSwap(false, true) {
		return
	}
	p.inflight.Add(1)
	go func() {
		defer p.inflight.Done()
		defer p.notifyCapacity() // a round can free workers to claim
		defer p.maintaining.Store(false)
		if err := p.maintain(ctx); err != nil {
			workerPollerLog.Warn("worker queue maintenance failed", "error", err)
		}
	}()
}

func (p *LocalWorkerPoller) maintain(ctx context.Context) error {
	// Renew live claims before the expiry sweep after scheduling pauses.
	p.renewActiveClaims(ctx)
	if err := workspace.RecoverHeldBranches(ctx); err != nil {
		workerPollerLog.Warn("worker folder stays held", "error", err)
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

// renewClaim returns why a claim ended. A claim that could not be renewed or
// read still stands: the next heartbeat looks again.
func (p *LocalWorkerPoller) renewClaim(ctx context.Context, jobID, claimToken string) error {
	renewed, err := p.Queue.RenewClaim(ctx, jobID, claimToken)
	if renewed && err == nil {
		return nil
	}
	var stop jobStopState
	if err == nil {
		stop, err = readJobStopState(ctx, p.Queue, p.Tasks, jobID)
	}
	switch {
	case err != nil:
		if ctx.Err() == nil {
			workerPollerLog.Warn("worker claim renewal deferred", "job_id", jobID, "error", err)
		}
		return nil
	case stop.fenced:
		return context.Canceled
	default:
		return ErrClaimLost
	}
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
		if ended := p.renewClaim(ctx, claim.id, claim.token); ended != nil {
			claim.execution.cancel(ended)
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
		stop, readErr := readJobStopState(parentCtx, p.Queue, p.Tasks, task.ID)
		if stop.stopped {
			settleCtx, cancel := terminalOutcomeContext(parentCtx)
			defer cancel()
			p.settleCancellation(settleCtx, task, nil)
			return
		}
		if err := errors.Join(err, readErr); err != nil {
			// The expired lease returns the job to the queue.
			workerPollerLog.Warn("worker start left to its lease", "job_id", task.ID, "error", err)
			return
		}
		settleCtx, cancel := terminalOutcomeContext(parentCtx)
		defer cancel()
		p.settleFailedAttempt(settleCtx, task, ErrClaimLost)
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
		p.settleFailedAttempt(settleCtx, task, err)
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
		if _, err := p.Queue.ResumeReadyWaits(parentCtx); err != nil {
			workerPollerLog.Warn("waits not checked after parking; the next maintenance asks again", "job_id", task.ID, "error", err)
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
		p.settleFailedAttempt(failCtx, task, commitErr)
		return
	}
	workerPollerLog.Info("worker execute complete",
		"job_id", task.ID,
		"agent_type", task.AgentType,
		"status", result.Status,
	)
	p.publishCommittedOutcome(settleCtx, task.ID)
}

// settleFailedAttempt returns the job to the queue, or fails it and publishes that. A failure first ends
// the round's background programs; while they cannot be ended the claim is left to expire, and recovery
// settles the job.
func (p *LocalWorkerPoller) settleFailedAttempt(ctx context.Context, task *api.WorkerTask, runErr error) {
	var returned bool
	won, _ := p.commitTerminal(ctx, task, terminalFailedAttempt, func() (won bool, err error) {
		won, returned, err = settleFailedClaim(ctx, p.Queue, p.Tasks, task, runErr, func() error {
			releaseCtx := bgprocess.WithTerminationReason(ctx, bgprocess.TerminationWorkerCompleted)
			return p.Executor.AbortWorkerRuntime(releaseCtx, *task)
		})
		return won, err
	})
	switch {
	case !won:
	case returned:
		workerPollerLog.Info("worker attempt returned to queue", "job_id", task.ID, "agent_type", task.AgentType, "attempt", task.Attempt)
	default:
		p.publishCommittedOutcome(ctx, task.ID)
	}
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
	if execution := p.activeExecutionForClaim(task.ID, task.ClaimToken); execution != nil && execution.claimInlineJoin() {
		if stop, err := readJobStopState(ctx, p.Queue, p.Tasks, task.ID); stop.fenced || err != nil {
			return
		}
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
	if cur.Status != api.WorkerStatusRunning || cur.ClaimToken != task.ClaimToken {
		return false, nil
	}
	stop, err := readJobStopState(ctx, p.Queue, p.Tasks, task.ID)
	return stop.fenced, err
}

// terminalAction names the terminal write commitTerminal retries; it labels logs.
type terminalAction string

const (
	terminalFailedAttempt      terminalAction = "failed attempt"
	terminalCompletion         terminalAction = "completion"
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
				if ended := p.renewClaim(ctx, task.ID, task.ClaimToken); ended != nil {
					cancel(ended)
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
	if cur, ok, readErr := p.Tasks.ReadTask(settleCtx, task.ID); readErr == nil && ok && cur.Status != api.WorkerStatusRunning {
		return
	}
	p.settleFailedAttempt(settleCtx, task, &PermanentExecutionError{Err: err})
}

func terminalOutcomeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), workerOutcomeDeliveryLimit)
}

func (p *LocalWorkerPoller) outcomeDelivery() *OutcomeDelivery {
	p.deliveriesOnce.Do(func() {
		p.deliveries = NewOutcomeDelivery(p.Queue, p.Tasks, p.Outcomes)
	})
	return p.deliveries
}

func (p *LocalWorkerPoller) deliverPendingOutcomes(ctx context.Context) error {
	return p.outcomeDelivery().DeliverPending(ctx)
}

func (p *LocalWorkerPoller) deliverOutcome(ctx context.Context, task api.WorkerTask) error {
	return p.outcomeDelivery().deliver(ctx, task)
}

func (p *LocalWorkerPoller) publishCommittedOutcome(ctx context.Context, jobID string) {
	task, ok, err := p.Tasks.ReadTask(ctx, jobID)
	if err != nil {
		workerPollerLog.Warn("committed worker outcome could not be read", "job_id", jobID, "error", err)
		return
	}
	if !ok {
		workerPollerLog.Warn("committed worker outcome missing", "job_id", jobID)
		return
	}
	if err := p.Outcomes.deliver(ctx, *task); err != nil {
		workerPollerLog.Warn("worker terminal outcome failed", "job_id", jobID, "error", err)
	}
}
