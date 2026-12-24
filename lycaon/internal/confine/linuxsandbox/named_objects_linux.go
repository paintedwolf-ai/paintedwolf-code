//go:build linux

package linuxsandbox

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// How the performer finds the object a caller names, and where it lies in the
// sandbox's view. The performer follows /proc/self and its like as the caller,
// never as itself, and never through its own process entries.

// caller is the calling process and thread as the sandbox numbers them.
type caller struct{ process, thread int }

func (c pathCall) by() caller { return caller{process: c.SelfProcess, thread: c.SelfThread} }

// entry is where /proc/self or /proc/thread-self leads for the caller.
func (c caller) entry(name string) (string, bool) {
	own := strconv.Itoa(c.process)
	if name == "thread-self" {
		own += "/task/" + strconv.Itoa(c.thread)
	}
	return own, c.process > 0
}

// pin holds the object a path names without opening it. flags may add
// O_NOFOLLOW and O_DIRECTORY.
func pin(dirfd int, path string, flags, resolve uint64, by caller) (int, error) {
	how := unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC | flags, Resolve: resolve | unix.RESOLVE_NO_MAGICLINKS}
	fd, err := unix.Openat2(dirfd, path, &how)
	if err == nil && ownEntry(spelledPath(fd)) {
		_ = unix.Close(fd)
		fd, err = -1, unix.ELOOP
	}
	if !errors.Is(err, unix.ELOOP) || resolve != 0 {
		return fd, err
	}
	fd, err = walk(dirfd, path, flags, by)
	if err == nil && ownEntry(spelledPath(fd)) {
		_ = unix.Close(fd)
		return -1, unix.EACCES
	}
	return fd, err
}

// walk pins what a path names one component at a time, where the way leads
// through a process entry that names whoever follows it.
func walk(dirfd int, path string, flags uint64, by caller) (int, error) {
	const step = unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC
	start := func(path string, dir int) (int, error) {
		if strings.HasPrefix(path, "/") {
			return unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		}
		return unix.Openat(dir, ".", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	}
	at, err := start(path, dirfd)
	if err != nil {
		return -1, err
	}
	advance := func(next int) { _ = unix.Close(at); at = next }
	fail := func(err error) (int, error) { _ = unix.Close(at); return -1, err }
	for hops := 0; ; {
		path = strings.TrimLeft(path, "/")
		name, rest, folder := strings.Cut(path, "/")
		if name == "" {
			return at, nil
		}
		last := strings.Trim(rest, "/") == ""
		next, err := unix.Openat(at, name, step, 0)
		if err != nil {
			return fail(err)
		}
		var st unix.Stat_t
		if err := unix.Fstat(next, &st); err != nil {
			_ = unix.Close(next)
			return fail(err)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFLNK || (last && !folder && flags&unix.O_NOFOLLOW != 0) {
			advance(next)
			if last {
				if (folder || flags&unix.O_DIRECTORY != 0) && st.Mode&unix.S_IFMT != unix.S_IFDIR {
					return fail(unix.ENOTDIR)
				}
				return at, nil
			}
			path = rest
			continue
		}
		if hops++; hops > maxSymlinkHops {
			_ = unix.Close(next)
			return fail(unix.ELOOP)
		}
		where := spelledPath(at)
		if where != "/proc" && onProcfs(next) {
			// Such a link leads to an object, not to a path.
			_ = unix.Close(next)
			if ownEntry(where) {
				return fail(unix.EACCES)
			}
			if next, err = unix.Openat(at, name, unix.O_PATH|unix.O_CLOEXEC, 0); err != nil {
				return fail(err)
			}
			advance(next)
			path = rest
			if last && (folder || flags&unix.O_DIRECTORY != 0) {
				path = "."
			}
			continue
		}
		target, err := readlinkat(next, "")
		_ = unix.Close(next)
		if where == "/proc" && (name == "self" || name == "thread-self") {
			var known bool
			if target, known = by.entry(name); !known {
				err = unix.EACCES
			}
		}
		if err != nil {
			return fail(err)
		}
		if strings.HasPrefix(target, "/") {
			root, err := start(target, at)
			if err != nil {
				return fail(err)
			}
			advance(root)
		}
		if path = target; folder {
			path += "/" + rest
		}
	}
}

func onProcfs(fd int) bool {
	var st unix.Statfs_t
	return unix.Fstatfs(fd, &st) == nil && st.Type == unix.PROC_SUPER_MAGIC
}

// ownEntry reports whether a path lies in the performer's own process entry.
func ownEntry(where string) bool {
	rest, ok := strings.CutPrefix(where, "/proc/")
	if !ok {
		return false
	}
	id, _, _ := strings.Cut(rest, "/")
	if _, err := strconv.Atoi(id); err != nil {
		return false
	}
	return unix.Access("/proc/self/task/"+id, unix.F_OK) == nil
}

// spelledPath is how the kernel spells where fd is, or "".
func spelledPath(fd int) string {
	where, _ := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	return where
}

// objectPath names what a descriptor holds, where the kernel can spell it. An
// object that never had a path, such as a pipe, has a name without a slash.
func objectPath(fd int) (string, error) {
	where, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	if err != nil || !filepath.IsAbs(where) {
		return where, err
	}
	return pathInView(fd, where)
}

// ownMounts are the sandbox's mounts. Nothing in it can mount.
var ownMounts = sync.OnceValue(func() map[uint64]string {
	mounts := map[uint64]string{}
	table, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return mounts
	}
	defer func() { _ = table.Close() }()
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for lines := bufio.NewScanner(table); lines.Scan(); {
		fields := strings.Fields(lines.Text())
		if len(fields) < 5 {
			continue
		}
		if id, err := strconv.ParseUint(fields[0], 10, 64); err == nil {
			mounts[id] = unescape.Replace(fields[4])
		}
	}
	return mounts
})

// pathInView confirms where the kernel says fd is. A handle a program was
// given from outside the sandbox lies on a mount the sandbox does not have, and
// its path starts at that mount: it counts only where the view has the same
// object.
func pathInView(fd int, where string) (string, error) {
	const fields = unix.STATX_INO | unix.STATX_NLINK | unix.STATX_MNT_ID
	var held unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, fields, &held); err != nil {
		return "", err
	}
	mounts := ownMounts()
	if _, own := mounts[held.Mnt_id]; own {
		return where, nil
	}
	if held.Nlink == 0 && strings.HasPrefix(where, "/memfd:") {
		return strings.TrimPrefix(where, "/"), nil
	}
	there := func(path string) bool {
		var st unix.Statx_t
		return unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT, fields, &st) == nil &&
			st.Dev_major == held.Dev_major && st.Dev_minor == held.Dev_minor && st.Ino == held.Ino
	}
	if there(where) {
		return where, nil
	}
	for _, point := range mounts {
		if point != "/" && there(point+where) {
			return point + where, nil
		}
	}
	return "", unix.EACCES
}

// isPlaceholder reports whether an object belongs to a mask, which holds nothing.
func isPlaceholder(object int) bool {
	var st unix.Statfs_t
	return unix.Fstatfs(object, &st) == nil && st.Type == unix.TMPFS_MAGIC && st.Flags&unix.ST_RDONLY != 0
}
