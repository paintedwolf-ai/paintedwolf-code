//go:build linux

package osprocess

import (
	"errors"
	"os"
)

// Phase reads the recorded process's identity and state in one lookup.
func (inc Incarnation) Phase() Phase {
	if inc.PID <= 0 || inc.Start <= 0 {
		return PhaseGone
	}
	record, err := readLinuxStat(inc.PID)
	return phaseOf(inc, record, err, Alive)
}

// phaseOf judges what a look at inc's record found.
func phaseOf(inc Incarnation, record LinuxStat, err error, answers func(pid int) bool) Phase {
	current, err := identityOf(record, err, func() bool { return answers(inc.PID) })
	switch {
	case errors.Is(err, os.ErrProcessDone):
		return PhaseGone
	case err != nil:
		return PhaseUnknown
	case current != inc:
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
