package osprocess

import "errors"

// ErrUnidentified means that a process may answer at the recorded PID and could
// not be compared with the recorded one. It proves nothing about either.
var ErrUnidentified = errors.New("the recorded process could not be identified")

// Phase is where a process stands between its start and its removal from the
// process table.
type Phase int

const (
	// PhaseGone means the PID names nothing, or a later process.
	PhaseGone Phase = iota
	// PhaseRunning covers every process that can still run its own code.
	PhaseRunning
	// PhaseStopped means a signal or a debugger holds the process. It starts
	// nothing until it is let go.
	PhaseStopped
	// PhaseExited means only the parent's wait is outstanding.
	PhaseExited
	// PhaseUnknown means the process table could not be read; the process may run.
	PhaseUnknown
)

// MayRun reports that nothing proves the process has ended. A failed lookup
// proves nothing.
func (p Phase) MayRun() bool { return p != PhaseGone && p != PhaseExited }

// Reserves reports that the process still holds its ID, as an exited one does
// until its parent collects it.
func (p Phase) Reserves() bool { return p != PhaseGone && p != PhaseUnknown }
