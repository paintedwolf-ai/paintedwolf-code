//go:build darwin || linux

package fseffect

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/fssync"
)

// syncParentFD is for directory mutations without a durability result.
func syncParentFD(fd int) error {
	_, err := fsyncFD(fd)
	return err
}

// fsyncFD reports whether the held directory was flushed.
func fsyncFD(fd int) (synced bool, err error) {
	return syncFolderFD(fd, fssync.FD)
}

func syncFolderFD(fd int, sync func(int) error) (synced bool, err error) {
	err = sync(fd)
	if !errors.Is(err, unix.EBADF) {
		return err == nil, err
	}
	// When a traversal descriptor cannot be synced directly, reopen "."
	// read-only. Without read access the new name can be missing after
	// a power cut.
	rfd, openErr := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if openErr != nil {
		if errors.Is(openErr, unix.EACCES) || errors.Is(openErr, unix.EPERM) {
			return false, nil
		}
		return false, openErr
	}
	defer func() { _ = unix.Close(rfd) }()
	err = sync(rfd)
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
