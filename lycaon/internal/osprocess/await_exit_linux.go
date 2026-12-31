//go:build linux

package osprocess

import (
	"errors"

	"golang.org/x/sys/unix"
)

// AwaitExit blocks until child pid has exited without reaping it, which keeps
// its PID, process group and session ID reserved. It reports false when it could
// not observe the exit, so the caller must treat the child as possibly running.
func AwaitExit(pid int) bool {
	if pid <= 0 {
		return false
	}
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, unix.EINTR) {
			return err == nil
		}
	}
}

// Exited reports, without blocking or reaping, whether child pid has exited.
func Exited(pid int) bool {
	if pid <= 0 {
		return false
	}
	var info unix.Siginfo
	err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT|unix.WNOHANG, nil)
	return err == nil && info.Signo == int32(unix.SIGCHLD)
}
