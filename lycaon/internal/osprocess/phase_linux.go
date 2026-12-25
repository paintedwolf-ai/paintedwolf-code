//go:build linux

package osprocess

// Phase reads the recorded process's identity and state in one lookup.
func (inc Incarnation) Phase() Phase {
	if inc.PID <= 0 || inc.Start <= 0 {
		return PhaseGone
	}
	record, err := readLinuxStat(inc.PID)
	return phaseOf(inc, record, err, Alive)
}

// phaseOf judges what a look at inc's record found. A /proc that hides other
// users' processes has no record of a process that still answers.
func phaseOf(inc Incarnation, record LinuxStat, err error, answers func(pid int) bool) Phase {
	if processGone(err) && !answers(inc.PID) {
		return PhaseGone
	}
	if err != nil {
		return PhaseUnknown
	}
	if record.StartTime != uint64(inc.Start) { // #nosec G115 -- clock ticks since boot
		return PhaseGone
	}
	switch record.State {
	case 'T', 't':
		return PhaseStopped
	case 'Z', 'X', 'x':
		return PhaseExited
	default:
		return PhaseRunning
	}
}
