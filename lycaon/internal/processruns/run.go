// Package processruns keeps the durable record of every command, background and
// held-call handle, so a restart can tell a run it lost from a handle that
// never existed.
package processruns

import (
	"context"
	"time"
)

// Kind is what a handle runs.
type Kind string

const (
	KindProcess  Kind = "process"
	KindHeldCall Kind = "held_call"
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

// Outcome is the attempt's result in the shared task vocabulary.
type Outcome string

const (
	OutcomeSucceeded Outcome = "succeeded"
	OutcomeFailed    Outcome = "failed"
	OutcomeCanceled  Outcome = "canceled"
	OutcomeLost      Outcome = "lost"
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
	Kind                                Kind
	// Mode is empty for a held call.
	Mode string
	// Tool is the tool a held call runs, and empty for a process.
	Tool string
	// Command is screened by the recorder before it is stored.
	Command   string
	StartedAt time.Time
	// Running records work that is already under way when its handle is made.
	Running bool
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
	// RejectionCodes are the codes a held call was refused with, in feedback order.
	RejectionCodes []string
	// ExitCode is nil without an exit status, as for a held call.
	ExitCode *int
	// Signal names the signal that ended the process.
	Signal   string
	Refusals int
	At       time.Time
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
	// End writes the attempt's first terminal record and reports whether this
	// call wrote it. Later reports, and reports from another boot, write nothing.
	End(ctx context.Context, run Run, end End) (bool, error)
}

// Discard keeps no records, for a registry without a store.
var Discard Recorder = discard{}

type discard struct{}

func (discard) Start(_ context.Context, start Start) (Run, error) {
	return Run{Handle: start.Handle, Attempt: 1}, nil
}
func (discard) Running(context.Context, Run) error          { return nil }
func (discard) End(context.Context, Run, End) (bool, error) { return true, nil }
