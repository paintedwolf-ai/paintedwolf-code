package bgprocess

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/pkg/api"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostcmd"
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
	Cwd           string
	CommandLine   string
	OriginTool    string
	ToolCallID    string
	StartedAt     time.Time
	Continued     bool // The foreground evaluator is continuing its original invocation.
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
	ExitCode            int
	ActivityState       api.CommandActivityState
	ProgramStop         ProgramStop
	ProgramReceipt      *ProgramReceipt
	Observation         *confine.Observation
	FinishedAt          time.Time
	ExitAlreadyObserved bool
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
		Handle: handle, SessionID: sessionID, ProjectID: strings.TrimSpace(spec.ProjectID), RootSessionID: strings.TrimSpace(spec.RootSessionID),
		running: true, continued: spec.Continued, mode: JobModeBackground, kind: processKindProgram,
		processRuntimeState:     processRuntimeState{done: make(chan struct{}), cancelCause: cancel, onStop: spec.OnStop, startedAt: startedAt},
		processIOState:          processIOState{buffer: NewRingBuffer(r.ringBufferBytes), originTool: strings.TrimSpace(spec.OriginTool), toolCallID: strings.TrimSpace(spec.ToolCallID)},
		processConfinementState: processConfinementState{cwd: spec.Cwd},
		Stages:                  []hostcmd.StageResult{{Command: spec.CommandLine}},
	}
	proc.seed(spec.History)
	if proc.RootSessionID == "" {
		proc.RootSessionID = sessionID
	}
	r.jobs.mu.Lock()
	if spec.Continued && ctx.Err() != nil {
		r.jobs.mu.Unlock()
		cancel(nil)
		return "", context.Cause(ctx)
	}
	if r.jobs.closed || r.jobs.drains[sessionID] != nil {
		r.jobs.mu.Unlock()
		cancel(nil)
		return "", ErrRegistryClosed
	}
	if _, ok := r.jobs.checkAdmissionLocked(proc.ProjectID, sessionID, proc.RootSessionID, spec.Cwd); !ok {
		r.jobs.mu.Unlock()
		cancel(nil)
		return "", ErrTeardownInProgress
	}
	r.jobs.pruneCompletedLocked(sessionID)
	if r.jobs.countRunningBackgroundLocked(sessionID) >= r.jobs.maxBackground {
		err := r.jobs.backgroundCapacityErrorLocked(sessionID)
		r.jobs.mu.Unlock()
		cancel(nil)
		return "", err
	}
	if r.jobs.sessions[sessionID] == nil {
		r.jobs.sessions[sessionID] = make(map[string]*Process)
	}
	r.jobs.sessions[sessionID][handle] = proc
	r.jobs.workDirs[handle] = spec.Cwd
	event, publish := r.jobs.indexProjectProcessLocked(proc)
	r.jobs.mu.Unlock()
	if publish && r.Output.publishProject != nil {
		r.Output.publishProject(context.WithoutCancel(ctx), event)
	}
	r.sweeper.onJobStarted() //nolint:contextcheck // The sweeper loop outlives this call and holds its own context.
	stdout := streamWriter{proc: proc, stream: "stdout", publish: r.Output.publishStream}
	stderr := streamWriter{proc: proc, stream: "stderr", publish: r.Output.publishStream}
	go func() {
		settled, err := spec.Run(runCtx, stdout, stderr)
		exitCode := settled.ExitCode
		cancel(nil)
		r.jobs.mu.Lock()
		proc.running, proc.hasExit, proc.exitCode = false, true, exitCode
		proc.activityState = settled.ActivityState
		if settled.ExitAlreadyObserved {
			proc.exitObservationLocked().Observe()
		}
		proc.onStop = nil
		proc.programStopCode, proc.unstarted = settled.ProgramStop.Code, settled.ProgramStop.Unstarted
		proc.resources.programStop = settled.ProgramStop
		proc.resources.releaseNotices = settled.ReleaseNotices
		proc.programReceipt = settled.ProgramReceipt
		if settled.Observation != nil {
			obs := *settled.Observation
			proc.settledObservation = &obs
			if !proc.boundary.Applied && obs.Applied {
				proc.boundary.Applied = true
			}
		}
		proc.Stages[0].ExitCode, proc.Stages[0].Failed = &exitCode, exitCode != 0
		proc.failure = hostcmd.ExecFailureOf(err)
		proc.finishedAt = settled.FinishedAt
		if proc.finishedAt.IsZero() {
			proc.finishedAt = time.Now().UTC()
		}
		if settled.PersonWait != nil {
			proc.completedPersonWait = settled.PersonWait
		}
		if !proc.stopped {
			proc.reason = TerminationExited
		}
		r.jobs.pruneCompletedLocked(proc.SessionID)
		r.jobs.mu.Unlock()
		settleCtx := context.WithoutCancel(ctx)
		observation := r.Output.publishTerminal(settleCtx, proc)
		r.sweeper.onJobEnded()
		if spec.OnSettlement != nil && len(observation.Refusals.Refusals) > 0 {
			spec.OnSettlement(settleCtx, handle, observation)
		}
		close(proc.done)
	}()
	return handle, nil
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
