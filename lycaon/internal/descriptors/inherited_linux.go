package descriptors

import (
	"slices"

	"golang.org/x/sys/unix"
)

// markAllCloseOnExec reaches every number in the kernel, without a listing. It
// reports false on a kernel that lacks the call.
func markAllCloseOnExec(except []int) bool {
	next := uint(3)
	for _, fd := range slices.Sorted(slices.Values(except)) {
		if fd := uint(fd); fd > next {
			if unix.CloseRange(next, fd-1, unix.CLOSE_RANGE_CLOEXEC) != nil {
				return false
			}
		}
		next = max(next, uint(fd)+1)
	}
	return unix.CloseRange(next, ^uint(0), unix.CLOSE_RANGE_CLOEXEC) == nil
}
