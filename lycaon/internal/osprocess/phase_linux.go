//go:build linux

package osprocess

// Phase reads the recorded process's identity and state in one lookup.
func (inc Incarnation) Phase() Phase {
	if inc.PID <= 0 || inc.Start <= 0 {
		return PhaseGone
	}
	record, err := readLinuxStat(inc.PID)
	if processGone(err) {
		return PhaseGone
	}
	if err != nil {
		return PhaseUnknown
	}
	if record.StartTime != uint64(inc.Start) {
		return PhaseGone
	}
	switch record.State {
	case 'T':
		return PhaseStopped
	case 'Z', 'X':
		return PhaseExited
	default:
		return PhaseRunning
	}
}
