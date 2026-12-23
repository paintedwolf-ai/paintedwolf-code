//go:build linux

package exec

import (
	"math"

	"golang.org/x/sys/unix"
)

// fifoWaitAccepts reports whether waitOutputFIFO can wait on the descriptors;
// poll accepts any open descriptor.
func fifoWaitAccepts(...uintptr) bool { return true }

// waitOutputFIFO blocks until the FIFO is readable or done is signalled. Linux
// poll reports hangup only after a writer has connected.
func waitOutputFIFO(fd, done int) error {
	if fd < 0 || fd > math.MaxInt32 || done < 0 || done > math.MaxInt32 {
		return unix.EBADF
	}
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}, {Fd: int32(done), Events: unix.POLLIN}}
	_, err := unix.Poll(fds, -1)
	return err
}
