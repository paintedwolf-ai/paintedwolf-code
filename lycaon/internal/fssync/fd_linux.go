//go:build linux

package fssync

import "golang.org/x/sys/unix"

func flushFD(fd int) error {
	return retryInterrupted(fd, unix.Fsync)
}
