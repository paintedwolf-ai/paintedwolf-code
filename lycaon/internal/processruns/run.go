// Package processruns keeps the durable record of every command job, so a restart
// can tell a run it lost from a handle that never existed.
package processruns

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/questionledgers"
)

// Phase is how far an attempt has come. A started process is running only once
// its start is committed, so starting never proves that nothing ran.
type Phase string

const (
	PhaseStarting Phase = "starting"
	PhaseRunning  Phase = "running"
	PhaseEnded    Phase = "ended"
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
	ReasonHostRestarted  Reason = "host_restarted"
	// Runs that ended by themselves with an error beside their exit status.
	ReasonRedirectCommit Reason = "redirect_commit"
	ReasonStageLaunch    Reason = "stage_launch"
	ReasonRunFailed      Reason = "run_failed"
	// Start failures.
	ReasonHostStopping  Reason = "host_stopping"
	ReasonTeardown      Reason = "workspace_teardown"
	ReasonCapacity      Reason = "capacity"
	ReasonStartCanceled Reason = "start_canceled"
	ReasonLaunchFailed  Reason = "launch_failed"
)

// Start describes one attempt before its handle leaves the host.
type Start struct {
	Handle                              string
	SessionID, RootSessionID, ProjectID string
	Mode                                string
	// Command is screened by the recorder before it is stored.
	Command   string
	StartedAt time.Time
	// Running records work that is already under way when its handle is made.
	Running bool
	// Backgrounded marks a run whose starting call can return before its end.
	Backgrounded bool
}

// Run names one attempt of a handle.
type Run struct {
	Handle  string
	Attempt int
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
	Signal   string
	Refusals int
	At       time.Time
	// UnshownRefusals counts the refusals no result or notice has shown.
	UnshownRefusals int
	// Returned marks a backgrounded run whose starting call returned its end
	// after all.
	Returned bool
}

// owes reports whether the session that started a backgrounded run is owed this
// end, and whether it starts a turn. An end a person or the host brought about
// waits for the next turn.
func (e End) owes() (owed, startsTurn bool) {
	switch {
	case e.Returned, e.SubState == SubStateUnavailable, e.Reason == ReasonSessionEnded:
		return false, false
	case e.Reason == ReasonStoppedByAgent:
		return e.UnshownRefusals > 0, false
	}
	return true, e.SubState == SubStateExited || e.Reason == ReasonTimedOut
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
	return End{SubState: SubStateUnavailable, Outcome: OutcomeFailed, Reason: reason}
}

// Recorder commits each record before it returns.
type Recorder interface {
	Start(ctx context.Context, start Start) (Run, error)
	// Running records that the attempt's process started.
	Running(ctx context.Context, run Run) error
	// Background records that the starting call returned before the run's end.
	Background(ctx context.Context, run Run) error
	// End writes the attempt's first terminal record and reports whether this
	// call wrote it. Later reports, and reports from another boot, write nothing.
	End(ctx context.Context, run Run, end End) (bool, error)
}

// Discard keeps no records, for a registry without a store. Its runs have no
// attempt.
var Discard Recorder = discard{}

type discard struct{}

func (discard) Start(_ context.Context, start Start) (Run, error) {
	return Run{Handle: start.Handle}, nil
}
func (discard) Running(context.Context, Run) error          { return nil }
func (discard) Background(context.Context, Run) error       { return nil }
func (discard) End(context.Context, Run, End) (bool, error) { return true, nil }
