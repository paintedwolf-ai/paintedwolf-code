//go:build linux

package linuxsandbox

import (
	"errors"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const refusalRead = "file-read-data"

// read opens an object for its content. The object is pinned first, decided by
// where it is, and then opened itself, so nothing is resolved a second time.
func (f creationFloors) read(dirfd int, call pathCall) (pathResult, int) {
	pin := unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC | call.Flags&(unix.O_NOFOLLOW|unix.O_DIRECTORY), Resolve: call.Resolve}
	object, err := unix.Openat2(dirfd, call.Path, &pin)
	if err != nil {
		return errnoResult(err), -1
	}
	where, err := objectPath(object, dirfd, call)
	if own, ok := callersOwn(where, call); ok {
		_ = unix.Close(object)
		if object, err = unix.Openat2(unix.AT_FDCWD, own, &pin); err == nil {
			where, err = objectPath(object, unix.AT_FDCWD, call)
		}
	}
	if err != nil {
		if object >= 0 {
			_ = unix.Close(object)
		}
		return errnoResult(err), -1
	}
	if f.refusesRead(where, isRegular(object)) && !isPlaceholder(object) {
		_ = unix.Close(object)
		return pathResult{Errno: int(unix.EACCES), Refusal: &Refusal{Operation: refusalRead, Target: where}}, -1
	}
	if call.Flags&unix.O_PATH != 0 {
		return pathResult{}, object
	}
	flags := int(call.Flags &^ (unix.O_NOFOLLOW | unix.O_DIRECTORY))
	if mayWait(call.Flags) {
		var st unix.Stat_t
		if unix.Fstat(object, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFIFO {
			return pathResult{wait: &fifoOpen{handle: object, flags: flags, dev: uint64(st.Dev), ino: st.Ino}}, -1
		}
	}
	defer func() { _ = unix.Close(object) }()
	fd, err := unix.Open("/proc/self/fd/"+strconv.Itoa(object), flags|unix.O_CLOEXEC, 0)
	return errnoResult(err), fd
}

// objectPath names a pinned object in the sandbox's view. One whose path is
// longer than the kernel spells is named by its folder.
func objectPath(object, dirfd int, call pathCall) (string, error) {
	where, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(object))
	if !errors.Is(err, unix.ENAMETOOLONG) {
		return where, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(object, &st); err != nil {
		return "", err
	}
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		return folderPath(object)
	}
	p, err := resolveParent(dirfd, call.Path, call.Resolve)
	if err == nil && call.Flags&unix.O_NOFOLLOW == 0 {
		p, err = followFinal(p)
	}
	if err != nil {
		return "", unix.EACCES
	}
	defer p.close()
	var named unix.Stat_t
	if unix.Fstatat(p.fd, p.base, &named, unix.AT_SYMLINK_NOFOLLOW) != nil || named.Dev != st.Dev || named.Ino != st.Ino {
		return "", unix.EACCES
	}
	return p.path, nil
}

// callersOwn rewrites a process entry that a link such as /proc/self resolved
// to for the performer into the caller's.
func callersOwn(where string, call pathCall) (string, bool) {
	rest, ok := strings.CutPrefix(where, "/proc/"+strconv.Itoa(os.Getpid()))
	if !ok || call.SelfProcess <= 0 || (rest != "" && rest[0] != '/') {
		return "", false
	}
	own := "/proc/" + strconv.Itoa(call.SelfProcess)
	if thread, ok := strings.CutPrefix(rest, "/task/"); ok {
		_, below, _ := strings.Cut(thread, "/")
		return strings.TrimSuffix(own+"/task/"+strconv.Itoa(call.SelfThread)+"/"+below, "/"), true
	}
	return own + rest, true
}

func isRegular(object int) bool {
	var st unix.Stat_t
	return unix.Fstat(object, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG
}

// isPlaceholder reports whether an object belongs to a mask, which holds nothing.
func isPlaceholder(object int) bool {
	var st unix.Statfs_t
	return unix.Fstatfs(object, &st) == nil && st.Type == unix.TMPFS_MAGIC && st.Flags&unix.ST_RDONLY != 0
}
