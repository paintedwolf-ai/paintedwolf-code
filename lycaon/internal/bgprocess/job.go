package bgprocess

import (
	"context"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/indexwatch"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/pkg/api"
)

// JobMode describes how a command enters the process registry.
type JobMode string

const (
	JobModeAwaited    JobMode = "awaited"
	JobModeBackground JobMode = "background"
)

// TerminationReason is the host-observed reason a command reached terminal state.
type TerminationReason string

const (
	TerminationExited          TerminationReason = confine.TerminationExited
	TerminationTimedOut        TerminationReason = confine.TerminationTimedOut
	TerminationStopped         TerminationReason = "stopped"
	TerminationStoppedByAgent  TerminationReason = "stopped_by_agent"
	TerminationStoppedByUser   TerminationReason = "stopped_by_user"
	TerminationChatDeleted     TerminationReason = "chat_deleted"
	TerminationProjectDeleted  TerminationReason = "project_deleted"
	TerminationRootDetached    TerminationReason = "root_detached"
	TerminationAppQuit         TerminationReason = "app_quit"
	TerminationWorkerCompleted TerminationReason = "worker_completed"
	TerminationWorkerCancelled TerminationReason = "worker_canceled"
)

// IsStopped reports whether termination was requested rather than reached by process exit or timeout.
func (r TerminationReason) IsStopped() bool {
	switch r {
	case TerminationStopped,
		TerminationStoppedByAgent,
		TerminationStoppedByUser,
		TerminationChatDeleted,
		TerminationProjectDeleted,
		TerminationRootDetached,
		TerminationAppQuit,
		TerminationWorkerCompleted,
		TerminationWorkerCancelled:
		return true
	default:
		return false
	}
}

// Verdict returns what an ended command proves, with the reason when it proves
// nothing. Neither a stop nor a time limit is a failure of what was checked.
func (r TerminationReason) Verdict(boundaryRefusal string, succeeded bool) (verdict, reason string) {
	switch {
	case boundaryRefusal != "":
		return api.SourceVerdictUnverifiable, "boundary_refused"
	case r == TerminationTimedOut:
		return api.SourceVerdictUnverifiable, "host_deadline"
	case r.IsStopped():
		return api.SourceVerdictUnverifiable, "host_stopped"
	case succeeded:
		return api.SourceVerdictPassed, ""
	}
	return api.SourceVerdictFailed, ""
}

// DeliversToSession reports whether a terminal command should publish session-scoped completion state.
func (r TerminationReason) DeliversToSession() bool {
	switch r {
	case TerminationChatDeleted,
		TerminationProjectDeleted,
		TerminationAppQuit,
		TerminationWorkerCompleted,
		TerminationWorkerCancelled:
		return false
	default:
		return true
	}
}

type terminationReasonKey struct{}

type causeTerminationReason struct {
	err    error
	reason TerminationReason
}

func (e causeTerminationReason) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return string(e.reason)
}

func (e causeTerminationReason) Unwrap() error { return e.err }

// WithCauseReason attaches a typed termination reason to a cancellation cause.
func WithCauseReason(cause error, reason TerminationReason) error {
	if reason == "" {
		return cause
	}
	return causeTerminationReason{err: cause, reason: reason}
}

// TerminationReasonOf returns the typed termination reason carried by err, if any.
func TerminationReasonOf(err error) TerminationReason {
	var typed causeTerminationReason
	if errors.As(err, &typed) {
		return typed.reason
	}
	return ""
}

// WithTerminationReason records the outer teardown reason on ctx when none is already set.
func WithTerminationReason(ctx context.Context, reason TerminationReason) context.Context {
	if ctx == nil || reason == "" {
		return ctx
	}
	if existing, ok := ctx.Value(terminationReasonKey{}).(TerminationReason); ok && existing != "" {
		return ctx
	}
	return context.WithValue(ctx, terminationReasonKey{}, reason)
}

// TerminationReasonFromContext returns the teardown reason on ctx, or fallback when absent.
func TerminationReasonFromContext(ctx context.Context, fallback TerminationReason) TerminationReason {
	if ctx != nil {
		if reason, ok := ctx.Value(terminationReasonKey{}).(TerminationReason); ok && reason != "" {
			return reason
		}
		if reason := TerminationReasonOf(context.Cause(ctx)); reason != "" {
			return reason
		}
	}
	return fallback
}

var (
	ErrCommandInFlight  = errors.New("awaited command already in flight")
	ErrDuplicateRunning = errors.New("identical command already running")
)

// Hooks are the registry's only outward lifecycle ports.
type Hooks struct {
	Publish        StreamPublisher
	PublishProject ProjectBackgroundPublisher
	Complete       CompletionPublisher
	// Refused hears of a visible job that went on after a refused program of it
	// had failed.
	Refused RefusalPublisher
	// Runs keeps the durable record of each command job. Terminals have none.
	Runs processruns.Recorder
}

// ReportedOutputBytes is how much of the end of a command's output the report of
// its end holds.
const ReportedOutputBytes = 4096

// CompletionPublisher receives one terminal result for every visible command job.
type CompletionPublisher func(ctx context.Context, completion Completion)

// PipelineSpec is the complete, immutable identity and lifecycle policy for a command job.
type PipelineSpec struct {
	IsCheck         bool
	Cwd             string
	SessionID       string
	RootSessionID   string
	ProjectID       string
	Request         hostcmd.Request
	Runner          *hostcmd.Runner
	Mode            JobMode
	OriginTool      string
	ToolCallID      string
	RunID           string
	UserIntentID    string
	WorkflowRunID   string
	Timeout         time.Duration
	AllowConcurrent bool
	Facts           confine.SpawnFacts
}

// JobSnapshot is the bounded command ledger exposed to coordinator assembly.
type JobSnapshot struct {
	Handle     string
	Attempt    int
	Mode       JobMode
	OriginTool string
	StartedAt  time.Time
	Timeout    time.Duration
	Stages     []hostcmd.StageResult
	// Exited marks a job that ended on its own.
	Exited   bool
	ExitCode int
	// Refusals counts what the sandbox refused an exited job, or is nil when
	// reports were lost.
	Refusals *int
}

// RootProcess identifies one live background process running under a workspace root.
type RootProcess struct {
	Handle    string
	SessionID string
}

// StartConflict describes the live jobs that prevented a new command from starting.
type StartConflict struct {
	Kind    error
	Handles []string
}

func (e *StartConflict) Error() string {
	if errors.Is(e.Kind, ErrDuplicateRunning) {
		return ErrDuplicateRunning.Error()
	}
	return ErrCommandInFlight.Error()
}

func (e *StartConflict) Unwrap() error { return e.Kind }

// ProgramReceipt summarizes the settled durable receipt handles of a continued program job.
type ProgramReceipt struct {
	ProgramID       string
	StdoutRef       string
	StderrRef       string
	EffectCertainty string
}

// Completion is the terminal, host-authoritative result for one command job.
type Completion struct {
	ProgramStop    ProgramStop
	ProgramReceipt *ProgramReceipt
	// Feedback is what the job raised that no result has told yet.
	Feedback []api.ToolFeedback
	// ReleaseNotices returns admission after the completion consumer finishes.
	ReleaseNotices    func()
	IsCheck           bool
	SourceRevision    string
	SourceRootDigest  string
	VerificationStart hostcmd.VerificationStartSnapshot
	Cwd               string
	Handle            string
	Attempt           int
	SessionID         string
	RootSessionID     string
	ProjectID         string
	OriginTool        string
	ToolCallID        string
	RunID             string
	UserIntentID      string
	WorkflowRunID     string
	Mode              JobMode
	StartedAt         time.Time
	FinishedAt        time.Time
	// PersonWait is the part of Elapsed spent waiting on a person.
	PersonWait        time.Duration
	TerminationReason TerminationReason
	ExitCode          int
	// Failure is the run error the exit status does not carry.
	Failure *hostcmd.ExecFailure
	Stages  []hostcmd.StageResult
	Tail    string
	// BoundaryRefusal attributes a failed run to confinement.
	BoundaryRefusal string
	// GuidanceCodes classify a confinement refusal.
	GuidanceCodes []policycode.Code
	// Observation records the confinement boundary.
	Observation confine.Observation
	// IndexWatch is the Git index captured at spawn; the consumer releases it.
	IndexWatch indexwatch.Snapshot
}

func (c Completion) Elapsed() time.Duration {
	if c.StartedAt.IsZero() || c.FinishedAt.IsZero() {
		return 0
	}
	return c.FinishedAt.Sub(c.StartedAt)
}

// RunTime is Elapsed less the time the job waited on a person.
func (c Completion) RunTime() time.Duration {
	return max(c.Elapsed()-c.PersonWait, 0)
}
