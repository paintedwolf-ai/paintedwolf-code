//go:build linux

package linuxsandbox

import (
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const refusalRead = "file-read-data"

// open decides an open and performs it. What is there already is pinned,
// decided by where it is, and then opened itself, so nothing is resolved a
// second time; a new file is only ever created at a name the floors allow.
func (f creationFloors) open(dirfd int, call pathCall) (pathResult, int) {
	for {
		const exclusive = unix.O_CREAT | unix.O_EXCL
		if call.Flags&exclusive != exclusive {
			object, err := pin(dirfd, call.Path, call.Flags&(unix.O_NOFOLLOW|unix.O_DIRECTORY), call.Resolve, call.by())
			if err == nil {
				return f.openObject(object, dirfd, call)
			}
			if call.Flags&unix.O_CREAT == 0 || !errors.Is(err, unix.ENOENT) {
				return errnoResult(err), -1
			}
		}
		result, fd := f.openNew(dirfd, call)
		if result.Errno == int(unix.EEXIST) && call.Flags&unix.O_EXCL == 0 {
			// Another program created it meanwhile.
			continue
		}
		return result, fd
	}
}

// openNew creates the file a call names; it fails where one exists.
func (f creationFloors) openNew(dirfd int, call pathCall) (pathResult, int) {
	p, err := resolveParent(dirfd, call.Path, call.Resolve, call.by())
	if errors.Is(err, errPlainName) || (err == nil && strings.HasSuffix(call.Path, "/")) {
		defer p.close()
		if err == nil && f.refuses(createEntry, p.path) {
			return refusal(refusalCreate, p), -1
		}
		return pathResult{Errno: int(unix.EISDIR)}, -1
	}
	if err != nil {
		return errnoResult(err), -1
	}
	if call.Flags&(unix.O_NOFOLLOW|unix.O_EXCL) == 0 && call.Resolve&unix.RESOLVE_NO_SYMLINKS == 0 {
		if p, err = followFinal(p, call.by()); err != nil {
			return errnoResult(err), -1
		}
	}
	defer p.close()
	if f.refuses(createEntry, p.path) {
		return refusal(refusalCreate, p), -1
	}
	fd, err := createOnly(p.fd, p.base, call)
	return f.writeResult(err, refusalCreate, p), fd
}

// createOnly creates a file that must not exist yet, with the caller's flags.
func createOnly(dirfd int, name string, call pathCall) (int, error) {
	how := unix.OpenHow{Flags: call.Flags | unix.O_EXCL | unix.O_NOFOLLOW | unix.O_CLOEXEC, Mode: uint64(call.Mode), Resolve: call.Resolve}
	return unix.Openat2(dirfd, name, &how)
}

// openObject decides and opens what a call's path led to, and takes the handle.
func (f creationFloors) openObject(object, dirfd int, call pathCall) (pathResult, int) {
	if call.Flags&unix.O_PATH != 0 {
		return pathResult{}, object
	}
	var st unix.Stat_t
	err := unix.Fstat(object, &st)
	if err == nil && st.Mode&unix.S_IFMT == unix.S_IFCHR && st.Rdev == anyTerminal {
		if object, err = callersTerminal(object, call.by()); err == nil {
			err = unix.Fstat(object, &st)
		}
	}
	if err != nil {
		closeHandle(object)
		return errnoResult(err), -1
	}
	where, err := placeOf(object, st, dirfd, call)
	if err != nil {
		closeHandle(object)
		return errnoResult(err), -1
	}
	at := parent{fd: object, path: where}
	reads := call.Flags&unix.O_ACCMODE != unix.O_WRONLY
	writes := call.Flags&(unix.O_ACCMODE|unix.O_TRUNC) != 0
	if filepath.IsAbs(where) {
		switch {
		case writes && (f.refuses(createEntry, where) || f.held.holds(object, st)):
			defer closeHandle(object)
			return refusal(refusalCreate, at), -1
		case reads && (f.refusesRead(where) || f.hidden.holds(object, st)) && !isPlaceholder(object):
			defer closeHandle(object)
			return pathResult{Errno: int(unix.EACCES), Refusal: &Refusal{Operation: refusalRead, Target: where}}, -1
		}
	}
	if call.Flags&unix.O_CREAT != 0 && st.Mode&unix.S_IFMT == unix.S_IFDIR {
		closeHandle(object)
		return pathResult{Errno: int(unix.EISDIR)}, -1
	}
	flags := call.Flags &^ (unix.O_NOFOLLOW | unix.O_CREAT)
	if call.Flags&unix.O_TMPFILE != unix.O_TMPFILE {
		flags &^= unix.O_DIRECTORY
	}
	if mayWait(flags) && st.Mode&unix.S_IFMT == unix.S_IFIFO {
		return pathResult{wait: &fifoOpen{handle: object, flags: int(flags), dev: uint64(st.Dev), ino: st.Ino}}, -1
	}
	defer closeHandle(object)
	fd, err := unix.Open("/proc/self/fd/"+strconv.Itoa(object), int(flags)|unix.O_CLOEXEC, call.Mode)
	return f.writeResult(err, refusalCreate, at), fd
}

func closeHandle(fd int) {
	if fd >= 0 {
		_ = unix.Close(fd)
	}
}

// placeOf names a pinned object. One whose path is longer than the kernel
// spells is named by its folder.
func placeOf(object int, st unix.Stat_t, dirfd int, call pathCall) (string, error) {
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		return folderPath(object)
	}
	where, err := objectPath(object)
	if !errors.Is(err, unix.ENAMETOOLONG) {
		return where, err
	}
	p, err := resolveParent(dirfd, call.Path, call.Resolve, call.by())
	if err == nil && call.Flags&unix.O_NOFOLLOW == 0 {
		p, err = followFinal(p, call.by())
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

// anyTerminal is the device /dev/tty: whoever opens it gets their own.
var anyTerminal = unix.Mkdev(5, 0)

// callersTerminal replaces a handle on anyTerminal by the terminal it means
// for the caller.
func callersTerminal(object int, by caller) (int, error) {
	path, errno := controllingTerminal(by.process)
	if errno == 0 && path == "/dev/tty" {
		return object, nil
	}
	_ = unix.Close(object)
	if errno != 0 {
		return -1, errno
	}
	return pin(unix.AT_FDCWD, path, 0, 0, by)
}

// filesAtLaunch identifies the files at the floors' locations.
func filesAtLaunch(fs Filesystem) launchFiles {
	f := newCreationFloors(fs)
	return launchFiles{Hidden: identities(f.hidden.paths), Protected: identities(f.held.paths)}
}

// identify returns a regular file's identity.
func identify(dirfd int, path string, flags int) (objectID, bool) {
	var st unix.Statx_t
	if unix.Statx(dirfd, path, flags|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_TYPE|unix.STATX_INO|unix.STATX_BTIME, &st) != nil ||
		st.Mode&unix.S_IFMT != unix.S_IFREG {
		return objectID{}, false
	}
	return objectID{Major: st.Dev_major, Minor: st.Dev_minor, Inode: st.Ino, Born: st.Btime.Sec*1e9 + int64(st.Btime.Nsec)}, true
}

// identities are the files at paths, for those that name one.
func identities(paths []string) []objectID {
	var out []objectID
	for _, path := range paths {
		if id, ok := identify(unix.AT_FDCWD, path, 0); ok {
			out = append(out, id)
		}
	}
	return out
}

func (h heldFiles) holds(object int, st unix.Stat_t) bool {
	if len(h.paths) == 0 || st.Nlink < 2 || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return false
	}
	id, ok := identify(object, "", unix.AT_EMPTY_PATH)
	if !ok || slices.Contains(h.atLaunch, id) {
		return true
	}
	return slices.ContainsFunc(h.paths, func(path string) bool {
		now, ok := identify(unix.AT_FDCWD, path, 0)
		return ok && now == id
	})
}
