//go:build unix && !linux

package exec

import "golang.org/x/sys/unix"

// fifoWaitAccepts reports whether waitOutputFIFO can wait on the descriptors;
// select is bounded by FD_SETSIZE.
func fifoWaitAccepts(fds ...uintptr) bool {
	for _, fd := range fds {
		if fd >= unix.FD_SETSIZE {
			return false
		}
	}
	return true
}

// waitOutputFIFO blocks until the FIFO is readable or done is signalled.
// Select observes the first writer close even with no data.
func waitOutputFIFO(fd, done int) error {
	var read unix.FdSet
	read.Set(fd)
	read.Set(done)
	_, err := unix.Select(max(fd, done)+1, &read, nil, nil, nil)
	return err
}
