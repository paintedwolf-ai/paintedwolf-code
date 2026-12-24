//go:build darwin

package exec

import (
	"errors"
	"fmt"
	"os/exec"
	"unsafe"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/sandboxmark"
	"golang.org/x/sys/unix"
)

// waitidPID is P_PID of <sys/wait.h>.
const waitidPID = 1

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
	n, err := unix.Kevent(kq, change[:], events[:], nil)
	for errors.Is(err, unix.EINTR) {
		n, err = unix.Kevent(kq, change[:], events[:], nil)
	}
	if err != nil || n == 0 {
		return false
	}
	// Registration is refused with ESRCH once a process has begun to exit.
	if events[0].Flags&unix.EV_ERROR != 0 && unix.Errno(events[0].Data) != unix.ESRCH {
		return false
	}
	return awaitCollectable(pid)
}

// awaitCollectable blocks until child pid, which has begun to exit, can be
// reaped. It cannot replace the kernel queue: waitid also returns for a child
// that was only stopped.
func awaitCollectable(pid int) bool {
	var info [16]uint64 // siginfo_t takes 104 bytes; its content is not used.
	for {
		// #nosec G103 -- The kernel writes only the siginfo_t that info has room for.
		_, _, errno := unix.Syscall6(unix.SYS_WAITID, waitidPID, uintptr(pid), uintptr(unsafe.Pointer(&info)),
			unix.WEXITED|unix.WNOWAIT, 0, 0)
		if errno != unix.EINTR {
			return errno == 0
		}
	}
}

// leaderExited reports, without blocking or reaping, whether child pid has exited.
func leaderExited(pid int) bool {
	inc, ok := osprocess.IncarnationOf(pid)
	return ok && inc.Phase() == osprocess.PhaseExited
}

// waitWithLaunchMark reaps cmd and settles its launch mark. It returns how many
// processes that ended, what it could not end, and the wait's own error.
func waitWithLaunchMark(cmd *exec.Cmd) (ended int, stopErr, waitErr error) {
	value, ok := preparedLifecycles.Load(cmd)
	if !ok {
		return 0, nil, cmd.Wait()
	}
	mark := value.(*preparedLifecycle).launchMark
	if mark.Path() == "" || cmd.Process == nil {
		return 0, nil, cmd.Wait()
	}
	if !leaderExited(cmd.Process.Pid) {
		// A failed observation cannot authorize settling a still-running launch.
		waitErr = cmd.Wait()
		ended, stopErr = settleLaunchMark(mark)
		return ended, stopErr, waitErr
	}
	// Release inherited output descriptors before native Wait starts draining.
	ended, stopErr = settleLaunchMark(mark)
	return ended, stopErr, cmd.Wait()
}

func settleLaunchMark(mark sandboxmark.Launch) (int, error) {
	ended, err := mark.Settle()
	if err != nil {
		err = fmt.Errorf("%w: %w", ErrStopIncomplete, err)
	}
	return ended, err
}
