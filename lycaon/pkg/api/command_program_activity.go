package api

// SettledActivityState is the activity state a settled program reports for
// itself when no activity of its own says otherwise. A program that is still
// active has no settled activity state.
func (s CommandProgramState) SettledActivityState() CommandActivityState {
	switch s {
	case CommandProgramStateCompleted:
		return CommandActivityStateCompleted
	case CommandProgramStateRejected:
		return CommandActivityStateRefused
	case CommandProgramStateFailed:
		return CommandActivityStateFailed
	case CommandProgramStateInterrupted:
		return CommandActivityStateInterrupted
	case CommandProgramStateRunning, CommandProgramStateWaiting:
	}
	return CommandActivityStateUnknown
}
