package exec

import (
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/osprocess"
)

// TerminateGrace is how long a terminated process tree has to exit on its
// termination signal before the guard kills it outright.
const TerminateGrace = 2 * time.Second

// ErrStopIncomplete marks a stop that could not end every program of a command,
// or could not find out whether it did.
var ErrStopIncomplete = errors.New("a program of the stopped command may still be running")

// OnlyProgramsLeft reports that err says nothing but that programs may be left:
// whatever was stopped is settled apart from them.
func OnlyProgramsLeft(err error) bool {
	if err == ErrStopIncomplete { //nolint:errorlint // The walk below looks at every link by itself.
		return true
	}
	switch wrapped := err.(type) { //nolint:errorlint // as above
	case interface{ Unwrap() error }:
		return OnlyProgramsLeft(wrapped.Unwrap())
	case interface{ Unwrap() []error }:
		causes := wrapped.Unwrap()
		return slices.Contains(causes, ErrStopIncomplete) || // with its cause beside it
			len(causes) > 0 && !slices.ContainsFunc(causes, func(cause error) bool { return !OnlyProgramsLeft(cause) })
	}
	return false
}

// stopIncomplete marks cause, if there is one, as what a stop left running.
func stopIncomplete(cause error) error {
	if cause == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrStopIncomplete, cause)
}

// recordStarted hands the identity of a started command to record, if there is one.
// The command has not been collected yet, so its ID names no other process.
func recordStarted(cmd *exec.Cmd, record func(osprocess.Incarnation) error) error {
	if record == nil {
		return nil
	}
	first, ok := osprocess.IncarnationOf(cmd.Process.Pid)
	if !ok {
		return fmt.Errorf("record process %d: it has no readable start time", cmd.Process.Pid)
	}
	return record(first)
}

// runGuard configures subprocess isolation and tears down process trees on cancel/timeout.
type runGuard interface {
	// configure prepares an unstarted command and takes over its cancellation,
	// so the command must come from exec.CommandContext — os/exec rejects a
	// Cancel hook on a context-free command at Start.
	configure(*exec.Cmd)
	// start starts a configured command with the output that its guard needs.
	start(*exec.Cmd) error
	// onStarted takes over a started command and hands its process to record, if
	// there is one. release hands over what a stop has left running.
	onStarted(cmd *exec.Cmd, record func(osprocess.Incarnation) error) error
	// wait snapshots surviving session members before reaping the leader. After a
	// stop it first gives them the rest of TerminateGrace and ends what remains.
	// Once a command that leaves its programs running has ended by itself, nothing
	// below signals them any more.
	// Its error is the command's own outcome; release tells what a stop left.
	wait(*exec.Cmd) error
	// settledProcesses reports the programs that the command had left running and
	// that the host ended: those a sandboxed command left at its end, and those
	// whose starter was gone when an unsandboxed command was stopped.
	settledProcesses() osprocess.Ended
	// leftRunning reports that the command ended by itself and what it started goes
	// on, and whether that still has the command's output open.
	leftRunning() (left, outputOpen bool)
	// servedPID is the supervisor's PID in its execution namespace once the
	// launch is confirmed, or 0 for an unsupervised command.
	servedPID() int
	// terminate asks the whole tree to exit and kills whatever remains after
	// TerminateGrace.
	terminate(*exec.Cmd)
	// kill ends the whole tree at once.
	kill(*exec.Cmd)
	// confirmEnding reports whether the leader is bound to exit: its exit was
	// observed (including via waitDone), or it accepted hard escalation. When
	// graceful termination is in flight for the leader, confirmEnding preserves
	// the grace window while awaiting exit or the escalation outcome. If exit
	// remains unobserved and escalation cannot be confirmed for the leader, it
	// returns false.
	confirmEnding(*exec.Cmd, <-chan struct{}) bool
	// relay delivers one signal to the tree without terminating it.
	relay(*exec.Cmd, syscall.Signal) bool
	// release runs once the leader is reaped, or was never started. After a stop
	// it ends what outlived the leader, within the same TerminateGrace, and
	// returns as ErrStopIncomplete what it could not end.
	release() error
}
