package bgprocess

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/pkg/api"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/policycode"
)

// processKindProgram is a host-evaluated background statement. It owns no OS
// process of its own; external stages it launches keep their own supervision.
const processKindProgram = "program"

// ProgramJobSpec is a background statement or continued root program. Run receives its
// context, which Stop cancels, and the registry's stdout/stderr capture.
type ProgramJobSpec struct {
	SessionID     string
	RootSessionID string
	ProjectID     string
	// Cwd shows the directory, and Folder is where it is.
	Cwd         string
	Folder      Folder
	CommandLine string
	OriginTool  string
	ToolCallID  string
	StartedAt   time.Time
	Continued   bool // The foreground evaluator is continuing its original invocation.
	// History is the confinement a continued program gathered in the foreground.
	History ProgramHistory
	// OnStop runs synchronously before an explicit Stop acknowledgment returns,
	// outside registry locks, and is not invoked on ordinary exit.
	OnStop func(reason TerminationReason)
	// OnSettlement receives the published refusal facts after the job finishes.
	OnSettlement func(context.Context, string, confine.Observation)
	Run          func(ctx context.Context, stdout, stderr io.Writer) (ProgramJobResult, error)
}

// ProgramStop carries the evaluator's terminal decision and its rendered feedback.
type ProgramStop struct {
	Code      string
	Feedback  string
	Unstarted UnstartedStatements
	// ChangesSaved and JobsStopped are what an interruption left behind: files
	// and databases already saved, and jobs that ended with the program.
	ChangesSaved, JobsStopped int64
}

// InterruptedByStop reports a program whose only stop is the one its
// termination reason names. Its code repeats that and is no refusal.
func (c Completion) InterruptedByStop() bool {
	return c.TerminationReason.IsStopped() && c.ProgramStop.Code == policycode.ToolOwnerInterrupted.String()
}

// UnstartedStatements names what a stop kept from starting: the first
// statement and how many there are.
type UnstartedStatements struct {
	First string
	Count int
}

// ProgramJobResult carries host notice facts separately from command bytes.
// The producing program collects them before releasing its lifetime hold.
type ProgramJobResult struct {
	ExitCode       int
	ActivityState  api.CommandActivityState
	ProgramStop    ProgramStop
	ProgramReceipt *ProgramReceipt
	// Feedback is what the job raised that no result has told yet.
	Feedback []api.ToolFeedback
	// Observation is how the program ended. The job has its refusals and Git
	// transports from the stages.
	Observation *confine.Observation
	FinishedAt  time.Time
	EndReturned bool
	// PersonWait includes any waits before the registry took over the job.
	PersonWait     *time.Duration
	ReleaseNotices func()
}

// StartProgram registers a native job beside pipeline jobs under the same
// session handles, capacity, Stop and output services.
func (r *Registry) StartProgram(ctx context.Context, spec ProgramJobSpec) (string, error) {
	if r == nil {
		return "", fmt.Errorf("background registry not configured")
	}
	sessionID := strings.TrimSpace(spec.SessionID)
	if sessionID == "" || spec.Run == nil {
		return "", fmt.Errorf("program job requires session and body")
	}
	startedAt := spec.StartedAt
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	}
	handle := uuid.NewString()
	runCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	proc := &Process{
		Handle: handle, SessionID: sessionID, ProjectID: strings.TrimSpace(spec.ProjectID), RootSessionID: strings.TrimSpace(spec.RootSessionID), rootID: spec.Folder.RootID,
		running: true, continued: spec.Continued, mode: JobModeBackground, kind: processKindProgram,
		processRuntimeState:     processRuntimeState{done: make(chan struct{}), cancelCause: cancel, onStop: spec.OnStop, startedAt: startedAt},
		processIOState:          processIOState{buffer: r.Output.newBuffer(sessionID), originTool: strings.TrimSpace(spec.OriginTool), toolCallID: strings.TrimSpace(spec.ToolCallID)},
		processConfinementState: processConfinementState{cwd: spec.Cwd},
		Stages:                  []hostcmd.StageResult{{Command: spec.CommandLine}},
	}
	proc.seed(spec.History)
	if proc.RootSessionID == "" {
		proc.RootSessionID = sessionID
	}
	if spec.Continued && ctx.Err() != nil {
		cancel(nil)
		return "", context.Cause(ctx)
	}
	// The host runs a program's body itself, so its start is already under way.
	err := r.admit(ctx, proc, spec.Folder.Dir, func() error {
		if spec.Continued && ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return r.jobs.capacityRefusalLocked(proc)
	})
	if err != nil {
		cancel(nil)
		return "", err
	}
	r.sweeper.onJobStarted() //nolint:contextcheck // The sweeper loop outlives this call and holds its own context.
	stdout := streamWriter{proc: proc, stream: "stdout", publish: r.Output.publishStream}
	stderr := streamWriter{proc: proc, stream: "stderr", publish: r.Output.publishStream}
	go func() {
		settled, err := spec.Run(runCtx, stdout, stderr)
		exitCode := settled.ExitCode
		failed := exitCode != 0 || err != nil
		if settled.ActivityState != "" {
			failed = settled.ActivityState != api.CommandActivityStateCompleted || err != nil
		}
		failure := hostcmd.ExecFailureOf(err)
		if runCtx.Err() != nil && onlyCanceled(err) {
			// Only a stop cancels a job, and the termination reason tells of it.
			failure = nil
		}
		cancel(nil)
		finishedAt := settled.FinishedAt
		if finishedAt.IsZero() {
			finishedAt = time.Now().UTC()
		}
		settleCtx := context.WithoutCancel(ctx)
		r.Output.settle(settleCtx, proc, jobExit{
			code: exitCode, failed: failed, stopCode: settled.ProgramStop.Code, failure: failure, at: finishedAt,
			observation: settled.Observation, returned: settled.EndReturned,
			byItself: err == nil && settled.ActivityState == api.CommandActivityStateCompleted,
			publish: func() {
				r.jobs.noteStopLocked(proc, err)
				proc.activityState = settled.ActivityState
				proc.unstarted = settled.ProgramStop.Unstarted
				proc.resources.programStop = settled.ProgramStop
				proc.resources.feedback = settled.Feedback
				proc.resources.releaseNotices = settled.ReleaseNotices
				proc.programReceipt = settled.ProgramReceipt
				proc.Stages[0].ExitCode, proc.Stages[0].Failed = &exitCode, failed
				if settled.PersonWait != nil {
					proc.completedPersonWait = settled.PersonWait
				}
			},
		})
		observation := r.Output.publishTerminal(settleCtx, proc)
		r.sweeper.onJobEnded()
		if spec.OnSettlement != nil && len(observation.Refusals.Refusals) > 0 {
			spec.OnSettlement(settleCtx, handle, observation)
		}
		close(proc.done)
	}()
	return handle, nil
}

// onlyCanceled reports that err is a cancellation with no other error beside it.
func onlyCanceled(err error) bool {
	switch wrapped := err.(type) { //nolint:errorlint // The tree is walked here; errors.Is hides an error beside the cancellation.
	case interface{ Unwrap() []error }:
		members := wrapped.Unwrap()
		return len(members) > 0 && !slices.ContainsFunc(members, func(member error) bool { return !onlyCanceled(member) })
	case interface{ Unwrap() error }:
		return onlyCanceled(wrapped.Unwrap())
	}
	return err == context.Canceled //nolint:errorlint // A leaf of the tree.
}

// Wait blocks until the handle settles or ctx ends, then returns its exit state.
func (r *ProcessLifecycle) Wait(ctx context.Context, sessionID, handle string) (exitCode int, stopped bool, err error) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return 0, false, err
	}
	if err := r.awaitSettled(ctx, proc); err != nil {
		return 0, false, err
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	return proc.exitCode, proc.stopped, nil
}
