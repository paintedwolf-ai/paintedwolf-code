// Package processruns keeps the durable record of every command job, so a restart
// can tell a run it lost from a handle that never existed.
package processruns

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/questionledgers"
)

// SubState is how an attempt ended.
type SubState string

const (
	SubStateExited      SubState = "exited"
	SubStateStopped     SubState = "stopped"
	SubStateUnavailable SubState = "unavailable"
	SubStateLost        SubState = "lost"
)

// Outcome is the attempt's result, one of the shared task outcomes.
type Outcome string

const (
	OutcomeSucceeded = Outcome(questionledgers.OutcomeSucceeded)
	OutcomeFailed    = Outcome(questionledgers.OutcomeFailed)
	OutcomeCanceled  = Outcome(questionledgers.OutcomeCanceled)
	OutcomeLost      = Outcome(questionledgers.OutcomeLost)
)

// Reason is the typed cause that an exit status does not carry. A start refused
// by host policy, or a program that policy stopped, carries that policy's code.
type Reason string

const (
	ReasonStoppedByAgent Reason = "stopped_by_agent"
	ReasonStoppedByUser  Reason = "stopped_by_user"
	ReasonTimedOut       Reason = "timed_out"
	ReasonRootDetached   Reason = "root_detached"
	ReasonAppQuit        Reason = "app_quit"
	ReasonSessionEnded   Reason = "session_ended"
	// ReasonEndUnknown is a run whose end no boot recorded.
	ReasonEndUnknown Reason = "end_unknown"
	// Runs that ended by themselves with an error beside their exit status.
	ReasonRedirectCommit Reason = "redirect_commit"
	ReasonStageLaunch    Reason = "stage_launch"
	ReasonRunFailed      Reason = "run_failed"
	// Start failures.
	ReasonHostStopping Reason = "host_stopping"
	ReasonTeardown     Reason = "workspace_teardown"
	ReasonCapacity     Reason = "capacity"
	// ReasonAlreadyRunning refuses a start for a command that is still running.
	ReasonAlreadyRunning Reason = "already_running"
	ReasonStartCanceled  Reason = "start_canceled"
	ReasonLaunchFailed   Reason = "launch_failed"
)

// Start describes one attempt before its handle leaves the host.
type Start struct {
	Handle                              string
	SessionID, RootSessionID, ProjectID string
	Mode                                string
	// Command is screened by the recorder before it is stored.
	Command   string
	StartedAt time.Time
	// Backgrounded marks a run whose starting call can return before its end.
	Backgrounded bool
}

// Run names one attempt of a handle.
type Run struct {
	Handle    string
	Attempt   int
	SessionID string
}

// End is an attempt's terminal record. Exited, Stopped and Unavailable build it.
type End struct {
	SubState SubState
	Outcome  Outcome
	Reason   Reason
	// Failure is the screened error text behind Reason.
	Failure string
	// ExitCode is nil without an exit status.
	ExitCode *int
	// Signal names the signal that ended the process.
	Signal string
	// Refusals is nil when reports of them were lost.
	Refusals *int
	At       time.Time
	// UnshownRefusals counts the refusals no result or notice has shown.
	UnshownRefusals int
	// Returned marks a backgrounded run whose starting call returned its end
	// after all.
	Returned bool
}

// owed reports whether the session that started a backgrounded run is owed this
// end.
func (e End) owed() bool {
	switch {
	case e.Returned, e.SubState == SubStateUnavailable, e.Reason == ReasonSessionEnded:
		return false
	case e.Reason == ReasonStoppedByAgent:
		return e.UnshownRefusals > 0
	}
	return true
}

// Exited ends a run that finished on its own.
func Exited(succeeded bool) End {
	outcome := OutcomeFailed
	if succeeded {
		outcome = OutcomeSucceeded
	}
	return End{SubState: SubStateExited, Outcome: outcome}
}

// Stopped ends a run something else stopped.
func Stopped(reason Reason) End {
	return End{SubState: SubStateStopped, Outcome: OutcomeCanceled, Reason: reason}
}

// Unavailable ends a run whose start failed.
func Unavailable(reason Reason) End {
	return End{SubState: SubStateUnavailable, Outcome: OutcomeFailed, Reason: reason, Refusals: new(0)}
}

// Recorder commits each record before it returns.
type Recorder interface {
	Start(ctx context.Context, start Start) (Run, error)
	// Background records that the starting call returned before the run's end.
	Background(ctx context.Context, run Run) error
	// End writes the attempt's first terminal record and reports whether this
	// call wrote it. Later reports, and reports from another boot, write nothing.
	// An end that could not be written stays owed.
	End(ctx context.Context, run Run, end End) (bool, error)
	// Unrecorded returns, by handle, the ends of the session's runs that are
	// still owed.
	Unrecorded(sessionID string) map[string]End
	// WriteOwed writes the ends that are still owed. One that is refused again
	// stays owed and keeps no other from its record.
	WriteOwed(ctx context.Context) error
}

// Discard keeps no records, for a registry without a store. Its runs have no
// attempt.
var Discard Recorder = discard{}

type discard struct{}

func (discard) Start(_ context.Context, start Start) (Run, error) {
	return Run{Handle: start.Handle, SessionID: start.SessionID}, nil
}
func (discard) Background(context.Context, Run) error       { return nil }
func (discard) End(context.Context, Run, End) (bool, error) { return true, nil }
func (discard) Unrecorded(string) map[string]End            { return nil }
func (discard) WriteOwed(context.Context) error             { return nil }
