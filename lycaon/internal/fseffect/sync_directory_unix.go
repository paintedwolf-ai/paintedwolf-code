//go:build darwin || linux

package fseffect

import (
	"errors"
	"os"

	"github.com/lycaon/lycaon/internal/fssync"
	"golang.org/x/sys/unix"
)

// syncParentFD is for directory mutations without a durability result.
func syncParentFD(fd int) error {
	_, err := fsyncFD(fd)
	return err
}

// fsyncFD reports whether the held directory was flushed.
func fsyncFD(fd int) (synced bool, err error) {
	err = fssync.FD(fd)
	if !errors.Is(err, unix.EBADF) {
		return err == nil, err
	}
	// Traversal descriptors (O_PATH / O_SEARCH) cannot be fsynced directly;
	// reopen "." read-only when the directory allows reading. If the directory
	// cannot be opened for reading, skip fsync; the new name can be missing
	// after a power cut.
	rfd, openErr := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if openErr != nil {
		if errors.Is(openErr, unix.EACCES) || errors.Is(openErr, unix.EPERM) {
			return false, nil
		}
		return false, openErr
	}
	defer func() { _ = unix.Close(rfd) }()
	err = fssync.FD(rfd)
	return err == nil, err
}

// SyncDirectory flushes a staged directory after its children have been written.
func SyncDirectory(root *os.Root, path string) error {
	dir, err := root.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(fssync.File(dir), dir.Close())
}
