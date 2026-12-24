//go:build darwin

package osprocess

import "golang.org/x/sys/unix"

// Process status values from <sys/proc.h> on Darwin.
const (
	darwinProcStopped = 4 // SSTOP
	darwinProcZombie  = 5 // SZOMB
)

// StateOf reports the kernel scheduling state of inc on macOS. StateExited needs
// evidence: no process at the PID, a later one there, or a zombie.
func StateOf(inc Incarnation) ProcessState {
	if inc.PID <= 0 || inc.Start <= 0 {
		return StateUnknown
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", inc.PID)
	if err != nil || info == nil || int(info.Proc.P_pid) != inc.PID {
		if !Alive(inc.PID) {
			return StateExited
		}
		return StateUnknown
	}
	start := int64(info.Proc.P_starttime.Sec)*1_000_000 + int64(info.Proc.P_starttime.Usec)
	if start != inc.Start {
		return StateExited
	}
	switch info.Proc.P_stat {
	case darwinProcStopped:
		return StateStopped
	case darwinProcZombie:
		return StateExited
	default:
		return StateRunning
	}
}
