//go:build linux

package exec

import (
	"errors"
	"os/exec"

	"github.com/lycaon/lycaon/internal/confine"
	"golang.org/x/sys/unix"
)

// awaitLeaderExit blocks until child pid has exited without reaping it, keeping
// its PID, process group, and session ID reserved while the guard snapshots
// surviving session members. It reports false when it could not observe the
// exit, so the caller must treat the leader as possibly running.
func awaitLeaderExit(pid int) bool {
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

// leaderExited reports, without blocking or reaping, whether child pid has exited.
func leaderExited(pid int) bool {
	if pid <= 0 {
		return false
	}
	var info unix.Siginfo
	err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT|unix.WNOHANG, nil)
	return err == nil && info.Signo == int32(unix.SIGCHLD)
}

func waitWithLaunchMark(cmd *exec.Cmd) (ended int, stopErr, waitErr error) {
	waitErr = cmd.Wait()
	return confine.SettledProcesses(cmd), nil, waitErr
}
