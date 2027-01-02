//go:build !windows

package nativegen

import (
	"errors"
	"syscall"
)

// readAvailable reads from a nonblocking descriptor; an empty pipe yields zero
// bytes.
func readAvailable(fd uintptr, p []byte) (int, error) {
	for {
		n, err := syscall.Read(int(fd), p)
		switch {
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EAGAIN):
			return 0, nil
		case err != nil:
			return 0, err
		}
		return n, nil
	}
}
