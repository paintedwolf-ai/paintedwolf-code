//go:build unix

package descriptors

import "golang.org/x/sys/unix"

// maxInheritedProbe bounds the scan when the open descriptors cannot be
// listed, so a huge RLIMIT_NOFILE cannot delay the caller.
const maxInheritedProbe = 1 << 16

// RetainInherited keeps what this process's parent left open from the programs
// it starts: each then receives only the descriptors its launch places.
func RetainInherited() {
	for _, fd := range inherited(countNativeFDs) {
		unix.CloseOnExec(fd)
	}
}

// CloseInherited closes what this process's parent left open.
func CloseInherited() {
	for _, fd := range inherited(countNativeFDs) {
		_ = unix.Close(fd)
	}
}

// inherited lists the descriptors above the standard streams that lack
// close-on-exec. The Go runtime marks every descriptor it opens, so these came
// from the parent.
func inherited(list func() (map[uintptr]struct{}, bool)) []int {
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
