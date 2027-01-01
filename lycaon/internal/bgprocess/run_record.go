package bgprocess

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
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
	// A host program is already starting. Publish it in both indexes together.
	// Pipeline and terminal launches still wait for a child before indexing.
	var event api.ProjectBackgroundEvent
	var publish bool
	r.jobs.mu.Lock()
	err = r.jobs.placeLocked(proc, workDir, capacity)
	if err == nil && proc.kind == processKindProgram {
		event, publish = r.jobs.indexProjectProcessLocked(proc)
	}
	r.jobs.mu.Unlock()
	if err != nil {
		r.Output.recordEnd(ctx, proc, processruns.Unavailable(startFailureReason("", err)))
		return err
	}
	if publish && r.Output.publishProject != nil {
		r.Output.publishProject(context.WithoutCancel(ctx), event)
	}
	return nil
}

// refusalLocked reports why a job cannot enter the table now.
func (r *processTable) refusalLocked(proc *Process, workDir string, capacity func() error) error {
	if err := r.admissionLocked(proc, Folder{RootID: proc.rootID, Dir: workDir}); err != nil {
		return err
	}
	for _, stay := range proc.program.stays {
		if stay.Ended() {
			continue
		}
		if err := r.admissionLocked(proc, stay.folder); err != nil {
			return err
		}
	}
	r.pruneCompletedLocked(proc.SessionID)
	return capacity()
}

// admissionLocked reports why proc cannot start work in place now.
func (r *processTable) admissionLocked(proc *Process, place Folder) error {
	if r.closed || r.drains[proc.SessionID] != nil {
		return ErrRegistryClosed
	}
	if reason, ok := r.checkAdmissionLocked(proc.ProjectID, proc.SessionID, proc.RootSessionID, place); !ok {
		return r.teardownErrorLocked(proc.ProjectID, reason)
	}
	return nil
}

// teardownErrorLocked words the refusal checkAdmissionLocked gave.
func (r *processTable) teardownErrorLocked(projectID string, reason TerminationReason) error {
	if projectID != "" && r.fencedProjects[projectID] > 0 {
		return fmt.Errorf("%w: the project is being deleted", ErrTeardownInProgress)
	}
	if reason == TerminationRootDetached {
		return fmt.Errorf("%w: the folder is being removed", ErrTeardownInProgress)
	}
	return ErrTeardownInProgress
}

// place makes an admitted job visible to its session.
func (r *processTable) place(proc *Process, workDir string, capacity func() error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.placeLocked(proc, workDir, capacity)
}

func (r *processTable) placeLocked(proc *Process, workDir string, capacity func() error) error {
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
	case stopped == TerminationStopped, stopped == TerminationStoppedByAgent, stopped == TerminationStoppedByUser:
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

// jobExit is what the host saw when a job ended.
type jobExit struct {
	failed   bool
	code     int
	signal   string
	timedOut bool
	// byItself says that the command had ended before a stop reached it.
	byItself bool
	stopCode string
	failure  *hostcmd.ExecFailure
	at       time.Time
	// observation is what a program's own stages say about its boundary.
	observation *confine.Observation
	// returned marks a program whose starting call returned its end.
	returned bool
	// publish sets the facts that only this kind of job has.
	publish func()
}

// settle takes over once a job's writers have ended. It releases the last
// output, attempts to persist the end record (falling back to the store's
// in-memory owed queue for live visibility and retry on storage refusal; a
// host restart before retry commits leaves the row unended until RecoverLost
// marks it lost with end_unknown), and then, in one step, lets every reader
// find the job ended. The caller announces the end after.
func (r *Output) settle(ctx context.Context, proc *Process, exit jobExit) {
	r.jobs.mu.Lock()
	if proc.settling {
		r.jobs.mu.Unlock()
		return
	}
	// A stop from here on finds nothing to stop, so the recorded reason stands.
	proc.settling, proc.onStop = true, nil
	proc.program.endLocked()
	if exit.observation != nil {
		observation := exit.observation.WithoutStageReports()
		proc.settledObservation = &observation
		proc.boundary.Applied = proc.boundary.Applied || observation.Applied
	}
	reason := proc.reason
	if exit.timedOut {
		reason = TerminationTimedOut
	} else if !proc.stopped || exit.byItself || reason == "" {
		reason = TerminationExited
	}
	confinement, refusalsShown := proc.confinementLocked(), proc.refusals.count()
	r.jobs.mu.Unlock()
	r.finishOutput(ctx, proc)

	end := processruns.Exited(!exit.failed && exit.failure == nil)
	failure := ""
	if reason != TerminationExited {
		end = processruns.Stopped(reason.RunReason())
	} else {
		end.Reason, failure = exitReason(exit.stopCode, exit.failure)
	}
	if exit.code >= 0 {
		end.ExitCode = &exit.code
	}
	end.Signal, end.At = exit.signal, exit.at
	end.Returned = exit.returned
	refusals := confinement.SettledRefusals(ctx)
	end.Refusals = refusals.Counted()
	end.UnshownRefusals = max(0, len(refusals.Refusals)-refusalsShown)
	if failure != "" {
		end.Failure = r.ScreenCommand(ctx, processCaptureScope(proc), failure)
	}
	r.recordEnd(ctx, proc, end)

	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	proc.running, proc.hasExit = false, true
	proc.exitCode, proc.reason = exit.code, reason
	proc.failure, proc.programStopCode, proc.finishedAt = exit.failure, exit.stopCode, exit.at
	exit.publish()
	r.jobs.pruneCompletedLocked(proc.SessionID)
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
		slog.ErrorContext(ctx, "record process end", "session_id", proc.SessionID, "handle", proc.Handle, "err", err)
	}
}

// RunReason is the stop's cause in a durable run record, and empty for a job
// nothing stopped.
func (r TerminationReason) RunReason() processruns.Reason {
	switch r {
	case TerminationStopped:
		return processruns.ReasonStopped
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
