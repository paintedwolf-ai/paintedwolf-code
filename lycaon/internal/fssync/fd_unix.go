//go:build darwin || linux

package fssync

import (
	"errors"

	"golang.org/x/sys/unix"
)

// FD flushes a held descriptor to stable storage, by the same path as File.
func FD(fd int) error {
	return flushFD(fd)
}

// DriveFD hands a held descriptor to its drive, as Drive does for a file.
func DriveFD(fd int) error {
	return retryInterrupted(fd, unix.Fsync)
}

func retryInterrupted(fd int, sync func(int) error) error {
	for {
		if err := sync(fd); !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
