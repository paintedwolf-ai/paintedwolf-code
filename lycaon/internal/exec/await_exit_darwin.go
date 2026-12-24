//go:build darwin

package exec

import (
	"errors"
	"os/exec"

	"golang.org/x/sys/unix"
)

// darwinZombieStat is XNU's SZOMB process status in kinfo_proc.kp_proc.p_stat.
const darwinZombieStat = 5

// awaitLeaderExit blocks until child pid has exited without reaping it, keeping
// its PID, process group, and session ID reserved while the guard snapshots
// surviving session members. It reports false when it could not observe the
// exit, for example when kqueue has no descriptor left, so the caller must
// treat the leader as possibly running.
func awaitLeaderExit(pid int) bool {
	if pid <= 0 {
		return false
	}
	kq, err := unix.Kqueue()
	if err != nil {
		return false
	}
	defer func() { _ = unix.Close(kq) }()

	change := [1]unix.Kevent_t{{
		Ident:  uint64(pid),
		Filter: unix.EVFILT_PROC,
		Flags:  unix.EV_ADD | unix.EV_ENABLE | unix.EV_ONESHOT,
		Fflags: unix.NOTE_EXIT,
	}}
	var events [1]unix.Kevent_t
	n, err := unix.Kevent(kq, change[:], events[:], &unix.Timespec{})
	if err != nil || (n > 0 && events[0].Flags&unix.EV_ERROR != 0) {
		// Registration is refused for a leader that has already exited.
		return leaderExited(pid)
	}
	if n > 0 || leaderExited(pid) {
		return true
	}
	for {
		n, err = unix.Kevent(kq, nil, events[:], nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err == nil && n > 0 && events[0].Flags&unix.EV_ERROR == 0
	}
}

// leaderExited reports, without blocking or reaping, whether child pid has exited.
func leaderExited(pid int) bool {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	return err == nil && info != nil && int(info.Proc.P_pid) == pid && info.Proc.P_stat == darwinZombieStat
}

func waitWithLaunchMark(cmd *exec.Cmd) (int, error) {
	value, ok := preparedLifecycles.Load(cmd)
	if !ok {
		return 0, cmd.Wait()
	}
	mark := value.(*preparedLifecycle).launchMark
	if mark.Path() == "" || cmd.Process == nil {
		return 0, cmd.Wait()
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", cmd.Process.Pid)
	if err != nil || info == nil || info.Proc.P_stat != darwinZombieStat {
		// A failed observation cannot authorize settling a still-running launch.
		waitErr := cmd.Wait()
		ended, markErr := mark.Settle()
		return ended, joinLaunchMarkError(waitErr, markErr)
	}
	// Release inherited output descriptors before native Wait starts draining.
	ended, markErr := mark.Settle()
	return ended, joinLaunchMarkError(cmd.Wait(), markErr)
}

func joinLaunchMarkError(waitErr, markErr error) error {
	if markErr != nil {
		return errors.Join(waitErr, markErr)
	}
	return waitErr
}
