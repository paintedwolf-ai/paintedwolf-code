package osprocess

// Phase is where a process stands between its start and its removal from the
// process table.
type Phase int

const (
	// PhaseGone means the PID names nothing, or a later process.
	PhaseGone Phase = iota
	// PhaseRunning covers every process that can still run its own code.
	PhaseRunning
	// PhaseStopped means a signal holds the process; it starts nothing.
	PhaseStopped
	// PhaseExited means only the parent's wait is outstanding.
	PhaseExited
	// PhaseUnknown means the process table could not be read; the process may run.
	PhaseUnknown
)
