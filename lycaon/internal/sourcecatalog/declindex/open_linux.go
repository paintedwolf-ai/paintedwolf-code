//go:build linux

package declindex

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func rootSearchOpenFlags() int {
	return unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC
}

// Open opens fsPath relative to the held root directory using a single
// openat2(RESOLVE_NO_SYMLINKS|RESOLVE_BENEATH) call, falling back to
// osRoot.Open when no root fd is available or the kernel returns ENOSYS/EINVAL.
func (o *rootFileOpener) Open(fsPath string) (*os.File, error) {
	if err := validateRelPath(fsPath); err != nil {
		return nil, &os.PathError{Op: "openat2", Path: fsPath, Err: err}
	}
	if o == nil || o.osRoot == nil {
		return nil, &os.PathError{Op: "openat2", Path: fsPath, Err: os.ErrInvalid}
	}
	if o.rootFD < 0 || o.fallback.Load() {
		return openRootFallback(o.osRoot, fsPath)
	}
	how := &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_BENEATH,
	}
	var (
		fd  int
		err error
	)
	for {
		fd, err = unix.Openat2(o.rootFD, fsPath, how)
		if err != unix.EINTR {
			break
		}
	}
	if err != nil {
		if err == unix.ENOSYS || err == unix.EINVAL {
			o.fallback.Store(true)
			return openRootFallback(o.osRoot, fsPath)
		}
		return nil, &os.PathError{Op: "openat2", Path: fsPath, Err: err}
	}
	return os.NewFile(uintptr(fd), filepath.Join(o.osRoot.Name(), fsPath)), nil
}
