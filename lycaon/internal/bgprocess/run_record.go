package bgprocess

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// admit records a job's start and then places it in the table, so no reader can
// see a handle that has no record. A refusal before the record leaves none.
func (r *Registry) admit(ctx context.Context, proc *Process, workDir string, capacity func() error) error {
	r.jobs.mu.Lock()
	err := r.jobs.refusalLocked(proc, workDir, capacity)
	r.jobs.mu.Unlock()
	if err != nil {
		return err
	}
	proc.run, err = r.Output.runs.Start(ctx, processruns.Start{
		Handle: proc.Handle, SessionID: proc.SessionID, RootSessionID: proc.RootSessionID, ProjectID: proc.ProjectID,
		Mode: string(proc.mode), Command: hostcmd.CommandLine(proc.Stages),
		StartedAt: proc.startedAt, Backgrounded: !proc.silent,
	})
	if err != nil {
		return err
	}
	if err := r.jobs.place(proc, workDir, capacity); err != nil {
		r.Output.recordEnd(ctx, proc, processruns.Unavailable(startFailureReason("", err)))
		return err
	}
	return nil
}

// refusalLocked reports why a job cannot enter the table now.
func (r *processTable) refusalLocked(proc *Process, workDir string, capacity func() error) error {
	if r.closed || r.drains[proc.SessionID] != nil {
		return ErrRegistryClosed
	}
	if _, ok := r.checkAdmissionLocked(proc.ProjectID, proc.SessionID, proc.RootSessionID, workDir); !ok {
		return ErrTeardownInProgress
	}
	r.pruneCompletedLocked(proc.SessionID)
	return capacity()
}

// place makes an admitted job visible to its session.
func (r *processTable) place(proc *Process, workDir string, capacity func() error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.refusalLocked(proc, workDir, capacity); err != nil {
		return err
	}
	if r.sessions[proc.SessionID] == nil {
		r.sessions[proc.SessionID] = make(map[string]*Process)
	}
	r.sessions[proc.SessionID][proc.Handle] = proc
	r.workDirs[proc.Handle] = workDir
	return nil
}

// failStart records the failed start before anything waiting on the job wakes.
func (r *Registry) failStart(ctx context.Context, proc *Process, cause error) error {
	r.jobs.mu.Lock()
	reason := proc.reason
	r.jobs.mu.Unlock()
	r.Output.recordEnd(ctx, proc, processruns.Unavailable(startFailureReason(reason, cause)))
	return r.jobs.failStart(proc, cause)
}

func startFailureReason(stopped TerminationReason, cause error) processruns.Reason {
	var refused *toolrejection.ToolReject
	switch {
	case stopped == TerminationAppQuit, errors.Is(cause, ErrRegistryClosed):
		return processruns.ReasonHostStopping
	case stopped == TerminationStoppedByAgent, stopped == TerminationStoppedByUser:
		return processruns.ReasonStartCanceled
	case stopped == TerminationRootDetached, stopped.RunReason() == processruns.ReasonSessionEnded,
		errors.Is(cause, ErrTeardownInProgress):
		return processruns.ReasonTeardown
	case errors.As(cause, &refused) && !refused.Code.IsZero():
		return processruns.Reason(refused.Code.String())
	case errors.Is(cause, context.DeadlineExceeded):
		return processruns.ReasonTimedOut
	case errors.Is(cause, context.Canceled):
		return processruns.ReasonStartCanceled
	case errors.Is(cause, ErrBackgroundCapReached), errors.Is(cause, ErrAwaitedCapReached):
		return processruns.ReasonCapacity
	case errors.Is(cause, ErrDuplicateRunning), errors.Is(cause, ErrCommandInFlight):
		return processruns.ReasonAlreadyRunning
	default:
		return processruns.ReasonLaunchFailed
	}
}

// recordSettled writes a finished job's terminal record once. The caller holds
// endMu and has published the final output, and publishes the completion after
// it: a reader that finds the job ended has all of it, and a woken reader finds
// it ended.
func (r *Output) recordSettled(ctx context.Context, proc *Process) {
	r.jobs.mu.Lock()
	if proc.kind == processKindPTY || !proc.hasExit || proc.ended {
		r.jobs.mu.Unlock()
		return
	}
	end := processruns.Exited(proc.exitCode == 0 && proc.failure == nil)
	failure := ""
	if proc.reason != TerminationExited {
		end = processruns.Stopped(proc.reason.RunReason())
	} else {
		end.Reason, failure = exitReason(proc.programStopCode, proc.failure)
	}
	if code := proc.exitCode; code >= 0 {
		end.ExitCode = &code
	}
	end.Signal, end.At = proc.exitSignal, proc.finishedAt
	end.Returned = proc.endReturned
	confinement, refusalsShown := proc.confinementLocked(), proc.refusalsShown
	r.jobs.mu.Unlock()
	refusals := confinement.SettledRefusals(ctx)
	end.Refusals = len(refusals.Refusals) + refusals.Omitted
	end.UnshownRefusals = max(0, len(refusals.Refusals)-refusalsShown)
	if failure != "" {
		end.Failure = r.ScreenCommand(ctx, processCaptureScope(proc), failure)
	}
	r.jobs.mu.Lock()
	proc.ended = true
	r.jobs.mu.Unlock()
	r.recordEnd(ctx, proc, end)
	r.jobs.mu.Lock()
	proc.recorded = true
	r.jobs.mu.Unlock()
}

// exitReason is what an exit status does not say about a run that ended by
// itself.
func exitReason(stopCode string, failure *hostcmd.ExecFailure) (processruns.Reason, string) {
	reason, detail := processruns.Reason(stopCode), ""
	if failure == nil {
		return reason, detail
	}
	if reason == "" {
		reason = map[hostcmd.ExecFailureKind]processruns.Reason{
			hostcmd.ExecFailureRedirectCommit: processruns.ReasonRedirectCommit,
			hostcmd.ExecFailureStageLaunch:    processruns.ReasonStageLaunch,
			hostcmd.ExecFailureRun:            processruns.ReasonRunFailed,
		}[failure.Kind]
	}
	return reason, failure.Detail
}

func (r *Output) recordEnd(ctx context.Context, proc *Process, end processruns.End) {
	if end.At.IsZero() {
		end.At = time.Now().UTC()
	}
	if _, err := r.runs.End(ctx, proc.run, end); err != nil {
		r.jobs.mu.Lock()
		if r.unrecorded[proc.SessionID] == nil {
			r.unrecorded[proc.SessionID] = map[string]processruns.End{}
		}
		r.unrecorded[proc.SessionID][proc.Handle] = end
		r.jobs.mu.Unlock()
		slog.ErrorContext(ctx, "record process end", "session_id", proc.SessionID, "handle", proc.Handle, "err", err)
	}
}

// RunReason is the stop's cause in a durable run record, and empty for a job
// nothing stopped.
func (r TerminationReason) RunReason() processruns.Reason {
	switch r {
	case TerminationStoppedByAgent:
		return processruns.ReasonStoppedByAgent
	case TerminationStoppedByUser:
		return processruns.ReasonStoppedByUser
	case TerminationTimedOut:
		return processruns.ReasonTimedOut
	case TerminationRootDetached:
		return processruns.ReasonRootDetached
	case TerminationAppQuit:
		return processruns.ReasonAppQuit
	case TerminationChatDeleted, TerminationProjectDeleted, TerminationWorkerCompleted, TerminationWorkerCancelled:
		return processruns.ReasonSessionEnded
	case TerminationExited:
	}
	return ""
}

// ScreenCommand returns the text of a run record as it may be stored and shown.
func (r *Output) ScreenCommand(ctx context.Context, scope captureprojection.Scope, command string) string {
	screened, err := r.ProjectCapturedText(ctx, scope.ProjectID, scope.RootSessionID, scope.SessionID, "capture.process.command", command)
	if err != nil {
		return captureUnavailableText
	}
	return screened
}
