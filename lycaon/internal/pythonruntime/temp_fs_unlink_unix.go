//go:build unix

package pythonruntime

import (
	"errors"
	"path"
	"path/filepath"
	"syscall"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
	"golang.org/x/sys/unix"
)

func (f *ConfinedTempFS) removeEntry(rel string, dirOnly bool) experimentalsys.Errno {
	if rel == "." {
		if dirOnly {
			return experimentalsys.EINVAL
		}
		return experimentalsys.EISDIR
	}
	parent := path.Dir(rel)
	base := path.Base(rel)
	parentFile, err := f.root.Open(filepath.FromSlash(parent))
	if err != nil {
		return osErrToSysErrno(err)
	}
	defer func() { _ = parentFile.Close() }()

	flags := 0
	if dirOnly {
		flags = unix.AT_REMOVEDIR
	}
	if err := unix.Unlinkat(int(parentFile.Fd()), base, flags); err != nil {
		return unlinkErrnoToSys(err, dirOnly)
	}
	return 0
}

func unlinkErrnoToSys(err error, dirOnly bool) experimentalsys.Errno {
	var se syscall.Errno
	if errors.As(err, &se) {
		switch se {
		case unix.ENOENT:
			return experimentalsys.ENOENT
		case unix.ENOTDIR:
			return experimentalsys.ENOTDIR
		case unix.EISDIR:
			return experimentalsys.EISDIR
		case unix.ENOTEMPTY, unix.EEXIST:
			return experimentalsys.ENOTEMPTY
		case unix.EPERM:
			if !dirOnly {
				return experimentalsys.EISDIR
			}
			return experimentalsys.EPERM
		case unix.EACCES:
			return experimentalsys.EACCES
		case unix.EINVAL:
			return experimentalsys.EINVAL
		}
	}
	return osErrToSysErrno(err)
}
