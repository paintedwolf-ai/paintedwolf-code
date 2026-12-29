//go:build darwin

package declindex

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Darwin 24's fstatat_internal sets NAMEI_NOFOLLOW_ANY for this flag.
// The pinned x/sys version has no constant for SDK sys/fcntl.h's
// AT_SYMLINK_NOFOLLOW_ANY. Older kernels use the portable rooted path.
const atSymlinkNoFollowAny = 0x0800

var darwinNoFollowStat = func() bool {
	release, err := unix.Sysctl("kern.osrelease")
	if err != nil {
		return false
	}
	major, _, ok := strings.Cut(release, ".")
	v, err := strconv.Atoi(major)
	return ok && err == nil && v >= 24
}()

// lstatInRoot stats path relative to root without following a symlink in any
// path component (neither parent directories nor the leaf). On Darwin 24+ it
// uses fstatat(AT_SYMLINK_NOFOLLOW_ANY), falling back to component-by-component
// Lstat when the fast syscall or root descriptor is unavailable.
func lstatInRoot(root *os.Root, o *rootFileOpener, path string) (os.FileInfo, error) {
	if path == "." {
		if root == nil {
			return nil, &os.PathError{Op: "lstat", Path: path, Err: os.ErrInvalid}
		}
		return root.Lstat(".")
	}
	if err := validateRelPath(path); err != nil {
		return nil, &os.PathError{Op: "fstatat", Path: path, Err: err}
	}
	if o == nil || o.osRoot != root || o.rootFD < 0 || o.fallback.Load() || !darwinNoFollowStat {
		return lstatInRootWalk(root, path)
	}
	var st unix.Stat_t
	for {
		err := unix.Fstatat(o.rootFD, path, &st, atSymlinkNoFollowAny)
		if err == unix.EINTR {
			continue
		}
		if err == unix.EINVAL || err == unix.ENOSYS || err == unix.ENOTSUP {
			return lstatInRootWalk(root, path)
		}
		if err != nil {
			return nil, &os.PathError{Op: "fstatat", Path: path, Err: err}
		}
		break
	}
	return &rootStatInfo{name: path, sys: syscall.Stat_t{
		Dev: st.Dev, Mode: st.Mode, Nlink: st.Nlink, Ino: st.Ino,
		Uid: st.Uid, Gid: st.Gid, Rdev: st.Rdev,
		Atimespec: syscall.Timespec(st.Atim), Mtimespec: syscall.Timespec(st.Mtim),
		Ctimespec: syscall.Timespec(st.Ctim), Birthtimespec: syscall.Timespec(st.Btim),
		Size: st.Size, Blocks: st.Blocks, Blksize: st.Blksize, Flags: st.Flags,
		Gen: st.Gen, Lspare: st.Lspare, Qspare: st.Qspare,
	}}, nil
}

// The runtime's os.SameFile cannot compare a platform stat wrapper.
// Both snapshots retain the exact Darwin device and inode.
func sameRootFile(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return false
	}
	sa, _ := a.Sys().(*syscall.Stat_t)
	sb, _ := b.Sys().(*syscall.Stat_t)
	return sa != nil && sb != nil && sa.Dev == sb.Dev && sa.Ino == sb.Ino
}

// Keep the Darwin Stat_t shape for callers comparing change stamps.
type rootStatInfo struct {
	name string
	sys  syscall.Stat_t
}

func (fi *rootStatInfo) Name() string       { return filepath.Base(fi.name) }
func (fi *rootStatInfo) Size() int64        { return fi.sys.Size }
func (fi *rootStatInfo) Mode() os.FileMode  { return statModeToFileMode(uint32(fi.sys.Mode)) }
func (fi *rootStatInfo) ModTime() time.Time { return time.Unix(fi.sys.Mtimespec.Unix()) }
func (fi *rootStatInfo) IsDir() bool        { return fi.Mode().IsDir() }
func (fi *rootStatInfo) Sys() any           { return &fi.sys }

func statModeToFileMode(raw uint32) os.FileMode {
	mode := os.FileMode(raw & 0o777)
	switch raw & syscall.S_IFMT {
	case syscall.S_IFBLK, syscall.S_IFWHT:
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
