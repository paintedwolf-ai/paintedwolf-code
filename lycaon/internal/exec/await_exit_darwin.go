//go:build darwin

package exec

import (
	"context"
	"errors"
	"os/exec"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/osprocess"
)

// darwinZombieStat is XNU's SZOMB process status in kinfo_proc.kp_proc.p_stat.
const darwinZombieStat = 5

// awaitLeaderExit blocks until child pid has exited without reaping it, keeping
// its PID, process group, and session ID reserved while the guard snapshots
// surviving session members. It reports false when it could not observe the
// exit, for example when kqueue has no descriptor left, so the caller must
// treat the leader as possibly running.
func awaitLeaderExit(pid int) bool {
	leader, ok := osprocess.IncarnationOf(pid)
	return ok && leader.AwaitEnd(context.Background()) == nil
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
