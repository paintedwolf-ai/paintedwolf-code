package osprocess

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
	// PhaseUnknown means the process table could not be read, or that a process has
	// the PID and the recorded one has no start to compare. It may run.
	PhaseUnknown
)

// MayRun reports that nothing proves the process has ended. A failed lookup
// proves nothing.
func (p Phase) MayRun() bool { return p != PhaseGone && p != PhaseExited }

// Reserves reports that the process still holds its ID, as an exited one does
// until its parent collects it.
func (p Phase) Reserves() bool { return p != PhaseGone && p != PhaseUnknown }
