//go:build linux

package declindex

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// lstatInRoot stats path relative to root without following a symlink in any
// path component (neither parent directories nor the leaf). On Linux it uses
// openat2(O_PATH|O_NOFOLLOW|O_CLOEXEC, RESOLVE_NO_SYMLINKS|RESOLVE_BENEATH)
// followed by fstat, falling back to component-by-component Lstat when openat2
// or a root descriptor is unavailable.
func lstatInRoot(root *os.Root, o *rootFileOpener, path string) (os.FileInfo, error) {
	if path == "." {
		if root == nil {
			return nil, &os.PathError{Op: "lstat", Path: path, Err: os.ErrInvalid}
		}
		return root.Lstat(".")
	}
	if err := validateRelPath(path); err != nil {
		return nil, &os.PathError{Op: "openat2", Path: path, Err: err}
	}
	if o == nil || o.osRoot != root || o.rootFD < 0 || o.fallback.Load() {
		return lstatInRootWalk(root, path)
	}
	how := &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_BENEATH,
	}
	var (
		fd  int
		err error
	)
	for {
		fd, err = unix.Openat2(o.rootFD, path, how)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) {
			o.fallback.Store(true)
			return lstatInRootWalk(root, path)
		}
		return nil, &os.PathError{Op: "openat2", Path: path, Err: err}
	}
	defer func() { _ = unix.Close(fd) }()

	var st syscall.Stat_t
	for {
		err = syscall.Fstat(fd, &st)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return nil, &os.PathError{Op: "fstat", Path: path, Err: err}
	}
	return &rootStatInfo{name: path, sys: st}, nil
}

// The runtime's os.SameFile cannot compare a platform stat wrapper.
// Both snapshots retain the exact Linux device and inode.
func sameRootFile(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return false
	}
	sa, _ := a.Sys().(*syscall.Stat_t)
	sb, _ := b.Sys().(*syscall.Stat_t)
	return sa != nil && sb != nil && sa.Dev == sb.Dev && sa.Ino == sb.Ino
}

type rootStatInfo struct {
	name string
	sys  syscall.Stat_t
}

func (fi *rootStatInfo) Name() string       { return filepath.Base(fi.name) }
func (fi *rootStatInfo) Size() int64        { return fi.sys.Size }
func (fi *rootStatInfo) Mode() os.FileMode  { return statModeToFileMode(uint32(fi.sys.Mode)) }
func (fi *rootStatInfo) ModTime() time.Time { return time.Unix(fi.sys.Mtim.Unix()) }
func (fi *rootStatInfo) IsDir() bool        { return fi.Mode().IsDir() }
func (fi *rootStatInfo) Sys() any           { return &fi.sys }

func statModeToFileMode(raw uint32) os.FileMode {
	mode := os.FileMode(raw & 0o777)
	switch raw & syscall.S_IFMT {
	case syscall.S_IFBLK:
		mode |= os.ModeDevice
	case syscall.S_IFCHR:
		mode |= os.ModeDevice | os.ModeCharDevice
	case syscall.S_IFDIR:
		mode |= os.ModeDir
	case syscall.S_IFIFO:
		mode |= os.ModeNamedPipe
	case syscall.S_IFLNK:
		mode |= os.ModeSymlink
	case syscall.S_IFREG:
		// regular file
	case syscall.S_IFSOCK:
		mode |= os.ModeSocket
	default:
		mode |= os.ModeIrregular
	}
	if raw&syscall.S_ISGID != 0 {
		mode |= os.ModeSetgid
	}
	if raw&syscall.S_ISUID != 0 {
		mode |= os.ModeSetuid
	}
	if raw&syscall.S_ISVTX != 0 {
		mode |= os.ModeSticky
	}
	return mode
}
