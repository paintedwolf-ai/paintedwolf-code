//go:build darwin

package declindex

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func rootSearchOpenFlags() int {
	return unix.O_SEARCH | unix.O_DIRECTORY | unix.O_CLOEXEC
}

// Open opens fsPath relative to the held root directory using a single
// openat(O_RDONLY|O_NOFOLLOW_ANY|O_CLOEXEC|O_NONBLOCK) call, falling back to
// osRoot.Open when no root fd is available or the kernel returns ENOSYS/EINVAL.
//
// On Darwin, O_NOFOLLOW_ANY rejects symlinks in both intermediate and leaf
// components and is mutually exclusive with O_NOFOLLOW (combining both yields
// EINVAL in XNU). O_NONBLOCK ensures a post-Lstat replacement with a FIFO never
// blocks the worker before f.Stat() rejects the non-regular entry.
func (o *rootFileOpener) Open(fsPath string) (*os.File, error) {
	if err := validateRelPath(fsPath); err != nil {
		return nil, &os.PathError{Op: "openat", Path: fsPath, Err: err}
	}
	if o == nil || o.osRoot == nil {
		return nil, &os.PathError{Op: "openat", Path: fsPath, Err: os.ErrInvalid}
	}
	if o.rootFD < 0 || o.fallback.Load() {
		return openRootFallback(o.osRoot, fsPath)
	}
	const flags = unix.O_RDONLY | unix.O_NOFOLLOW_ANY | unix.O_CLOEXEC | unix.O_NONBLOCK
	var (
		fd  int
		err error
	)
	for {
		fd, err = unix.Openat(o.rootFD, fsPath, flags, 0)
		if err != unix.EINTR {
			break
		}
	}
	if err != nil {
		if err == unix.ENOSYS || err == unix.EINVAL {
			o.fallback.Store(true)
			return openRootFallback(o.osRoot, fsPath)
		}
		return nil, &os.PathError{Op: "openat", Path: fsPath, Err: err}
	}
	return os.NewFile(uintptr(fd), filepath.Join(o.osRoot.Name(), fsPath)), nil
}
