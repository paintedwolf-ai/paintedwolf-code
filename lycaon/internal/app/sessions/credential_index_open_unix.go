//go:build unix

package sessions

import (
	"errors"
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// openAnchoredRegularFile opens a single-component regular file relative to an
// already-verified parent os.Root without following symlinks or blocking on
// FIFOs/special files.
func openAnchoredRegularFile(parentDir *os.Root, name string) (*os.File, error) {
	dirFile, err := parentDir.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = dirFile.Close() }()
	fd, err := unix.Openat(int(dirFile.Fd()), name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EISDIR) || errors.Is(err, syscall.ENXIO) {
			return nil, errCredentialIdentityMismatch
		}
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	file := os.NewFile(uintptr(fd), name)
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, errCredentialIdentityMismatch
	}
	return file, nil
}
