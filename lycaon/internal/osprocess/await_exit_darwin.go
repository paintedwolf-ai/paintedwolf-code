//go:build darwin

package osprocess

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/unix"
)

// waitidPID is P_PID of <sys/wait.h>.
const waitidPID = 1

// AwaitExit blocks until child pid has exited without reaping it, which keeps
// its PID, process group and session ID reserved. It reports false when it could
// not observe the exit, for example when kqueue has no descriptor left, so the
// caller must treat the child as possibly running.
func AwaitExit(pid int) bool {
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
	if events[0].Flags&unix.EV_ERROR != 0 && unix.Errno(events[0].Data) != unix.ESRCH { //nolint:gosec // G115: EV_ERROR data holds a kernel errno.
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
		//nolint:staticcheck // SA1019: darwin has no x/sys/unix Waitid wrapper for WNOWAIT.
		_, _, errno := unix.Syscall6(unix.SYS_WAITID, waitidPID, uintptr(pid), uintptr(unsafe.Pointer(&info)),
			unix.WEXITED|unix.WNOWAIT, 0, 0)
		if errno != unix.EINTR {
			return errno == 0
		}
	}
}

// Exited reports, without blocking or reaping, whether child pid has exited.
func Exited(pid int) bool {
	inc, ok := IncarnationOf(pid)
	return ok && inc.Phase() == PhaseExited
}
