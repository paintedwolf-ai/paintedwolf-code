//go:build linux

package databasejourney

import (
	"errors"

	"golang.org/x/sys/unix"
)

// awaitLeaderExit blocks until child pid has exited without reaping it, keeping
// its PID and process group ID reserved until group cleanup completes.
func awaitLeaderExit(pid int) error {
	if pid <= 0 {
		return errors.New("invalid sidecar pid")
	}
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}

func groupHasNoLiveMembers(int) bool { return false }
