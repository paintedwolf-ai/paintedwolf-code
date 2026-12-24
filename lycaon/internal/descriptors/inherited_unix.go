//go:build unix

package descriptors

import (
	"slices"

	"golang.org/x/sys/unix"
)

// maxInheritedProbe bounds the scan when the open descriptors cannot be
// listed, so a huge RLIMIT_NOFILE cannot delay the caller.
const maxInheritedProbe = 1 << 16

// RetainInherited keeps the descriptors this process was started with from the
// programs it starts, except those named in passedOn. It belongs before the
// first start; later opens mark themselves.
func RetainInherited(passedOn ...int) {
	if markAllCloseOnExec(passedOn) {
		return
	}
	for _, fd := range unmarked(countNativeFDs) {
		if !slices.Contains(passedOn, fd) {
			unix.CloseOnExec(fd)
		}
	}
}

// CloseInherited closes the descriptors this process was started with.
func CloseInherited() {
	for _, fd := range unmarked(countNativeFDs) {
		_ = unix.Close(fd)
	}
}

// unmarked lists the descriptors above the standard streams that a started
// program would receive: inherited ones, and any opened without close-on-exec.
func unmarked(list func() (map[uintptr]struct{}, bool)) []int {
	open, listed := list()
	if !listed {
		open = probeRange()
	}
	var fds []int
	for id := range open {
		if id <= 2 {
			continue
		}
		if flags, err := unix.FcntlInt(id, unix.F_GETFD, 0); err == nil && flags&unix.FD_CLOEXEC == 0 {
			fds = append(fds, int(id))
		}
	}
	return fds
}

func probeRange() map[uintptr]struct{} {
	var limit unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_NOFILE, &limit) != nil {
		limit.Cur = maxInheritedProbe
	}
	open := make(map[uintptr]struct{})
	for fd := range uintptr(min(uint64(limit.Cur), maxInheritedProbe)) {
		open[fd] = struct{}{}
	}
	return open
}
