//go:build darwin || linux

package declindex

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func (o *rootFileOpener) initRootFD() {
	if o == nil || o.osRoot == nil {
		return
	}
	// Anchor directly to the exact held os.Root descriptor via "." first so
	// root path renames or symlinks cannot introduce a TOCTOU mismatch.
	if dirFile, err := o.osRoot.Open("."); err == nil {
		dupFD := -1
		if rawConn, connErr := dirFile.SyscallConn(); connErr == nil {
			var fcntlErr error
			ctrlErr := rawConn.Control(func(fd uintptr) {
				dupFD, fcntlErr = unix.FcntlInt(fd, unix.F_DUPFD_CLOEXEC, 0)
			})
			if ctrlErr == nil && fcntlErr == nil && dupFD >= 0 {
				_ = dirFile.Close()
				o.rootFD = dupFD
				return
			}
		}
		_ = dirFile.Close()
	}

	o.initRootSearchFD()
}

// initRootSearchFD opens the root directory with O_SEARCH (Darwin) or O_PATH
// (Linux) for execute-only roots where O_RDONLY on "." is denied, verifying
// os.SameFile identity against osRoot.Stat(".") before trusting the descriptor.
func (o *rootFileOpener) initRootSearchFD() {
	if o == nil || o.osRoot == nil {
		return
	}
	var (
		fd  int
		err error
	)
	for {
		fd, err = unix.Open(o.osRoot.Name(), rootSearchOpenFlags(), 0)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		return
	}
	if !sameRootFD(fd, o.osRoot) {
		_ = unix.Close(fd)
		return
	}
	o.rootFD = fd
}

func (o *rootFileOpener) closeRootFD() error {
	fd := o.rootFD
	if fd < 0 {
		return nil
	}
	o.rootFD = -1
	return unix.Close(fd)
}

func sameRootFD(fd int, osRoot *os.Root) bool {
	rootInfo, err := osRoot.Stat(".")
	if err != nil || !rootInfo.IsDir() {
		return false
	}
	rootSys, ok := rootInfo.Sys().(*syscall.Stat_t)
	if !ok || rootSys == nil {
		return false
	}
	var st unix.Stat_t
	for {
		err = unix.Fstat(fd, &st)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		return false
	}
	return st.Dev == rootSys.Dev && st.Ino == rootSys.Ino
}

var (
	errSymlinkComponent = unix.ELOOP
	errNotDirComponent  = unix.ENOTDIR
)

func isSymlinkOrEscapeErr(err error) bool {
	return errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EXDEV)
}

func isNotDirErr(err error) bool {
	return errors.Is(err, unix.ENOTDIR)
}

func openRootFallback(osRoot *os.Root, fsPath string) (*os.File, error) {
	return osRoot.OpenFile(fsPath, os.O_RDONLY|unix.O_NONBLOCK, 0)
}
