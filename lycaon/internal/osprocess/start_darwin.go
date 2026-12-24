//go:build darwin

package osprocess

import "golang.org/x/sys/unix"

// StartTime identifies one incarnation of pid in microseconds since the epoch.
// A reused pid reports a later start, so equality proves the same process.
func StartTime(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || info == nil || int(info.Proc.P_pid) != pid {
		return 0, false
	}
	return Listed(info).Start, true
}

// Listed names the process of one row of the kernel's process table.
func Listed(row *unix.KinfoProc) Incarnation {
	start := row.Proc.P_starttime
	return Incarnation{PID: int(row.Proc.P_pid), Start: int64(start.Sec)*1_000_000 + int64(start.Usec)}
}

// CommandName returns the kernel-recorded executable name of pid.
func CommandName(pid int) (string, bool) {
	if pid <= 0 {
		return "", false
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || info == nil || int(info.Proc.P_pid) != pid {
		return "", false
	}
	name := unix.ByteSliceToString(info.Proc.P_comm[:])
	return name, name != ""
}
