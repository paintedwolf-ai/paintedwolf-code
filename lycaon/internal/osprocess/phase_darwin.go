//go:build darwin

package osprocess

import (
	"errors"

	"golang.org/x/sys/unix"
)

// XNU's SSTOP and SZOMB in kinfo_proc.kp_proc.p_stat.
const (
	darwinStopped = 4
	darwinZombie  = 5
)

// Phase reads the recorded process's identity and state in one lookup.
func (inc Incarnation) Phase() Phase {
	if inc.PID <= 0 {
		return PhaseGone
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", inc.PID)
	// EIO is an empty answer: no process has the PID.
	if err != nil && !errors.Is(err, unix.EIO) {
		return PhaseUnknown
	}
	if err != nil || int(info.Proc.P_pid) != inc.PID {
		return PhaseGone
	}
	if inc.Start <= 0 {
		return PhaseUnknown
	}
	if darwinStart(info) != inc.Start {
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
