//go:build darwin

package osprocess

import (
	"errors"
	"os"
)

// XNU's SSTOP and SZOMB in kinfo_proc.kp_proc.p_stat.
const (
	darwinStopped = 4
	darwinZombie  = 5
)

// Phase reads the recorded process's identity and state in one lookup.
func (inc Incarnation) Phase() Phase {
	if inc.PID <= 0 || inc.Start <= 0 {
		return PhaseGone
	}
	info, err := darwinProcess(inc.PID)
	switch {
	case errors.Is(err, os.ErrProcessDone):
		return PhaseGone
	case err != nil:
		return PhaseUnknown
	case darwinStart(info) != inc.Start:
		return PhaseGone
	}
	switch info.Proc.P_stat {
	case darwinStopped:
		return PhaseStopped
	case darwinZombie:
		return PhaseExited
	default:
		return PhaseRunning
	}
}
