//go:build unix

package fseffect

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// RemoveRootEntry unlinks a file or removes an empty directory inside root
// without following symlinks, enforcing dirOnly atomically via unlinkat.
func RemoveRootEntry(root *os.Root, rel string, dirOnly bool) error {
	if rel == "." {
		if dirOnly {
			return ErrRootInvalid
		}
		return ErrRootIsDir
	}
	parent := path.Dir(rel)
	base := path.Base(rel)
	parentFile, err := root.Open(filepath.FromSlash(parent))
	if err != nil {
		return err
	}
	defer func() { _ = parentFile.Close() }()

	flags := 0
	if dirOnly {
		flags = unix.AT_REMOVEDIR
	}
	if err := unix.Unlinkat(int(parentFile.Fd()), base, flags); err != nil {
		return mapRootUnlinkErr(err, dirOnly)
	}
	return nil
}

func mapRootUnlinkErr(err error, dirOnly bool) error {
	var se syscall.Errno
	if errors.As(err, &se) {
		switch se {
		case unix.ENOENT:
			return ErrRootNotExist
		case unix.ENOTDIR:
			return ErrRootNotDir
		case unix.EISDIR:
			return ErrRootIsDir
		case unix.ENOTEMPTY, unix.EEXIST:
			return ErrRootNotEmpty
		case unix.EPERM:
			if !dirOnly {
				return ErrRootIsDir
			}
			return ErrRootPerm
		case unix.EACCES:
			return ErrRootAccess
		case unix.EINVAL:
			return ErrRootInvalid
		default:
			return err
		}
	}
	return err
}
