//go:build linux

package fspath

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// EntryIdentity is stable across renames and descendant edits.
func EntryIdentity(path string) (string, error) { return EntryIdentityAt(unix.AT_FDCWD, path) }

func EntryIdentityAt(parent int, path string) (string, error) {
	return entryIdentityAt(parent, path, unix.AT_SYMLINK_NOFOLLOW)
}

// FileIdentity is EntryIdentity for an entry already held open.
func FileIdentity(file *os.File) (string, error) {
	return entryIdentityAt(int(file.Fd()), "", unix.AT_EMPTY_PATH)
}

// atHandleFID asks for a handle that only identifies, which overlay and other
// file systems without exportable handles give since Linux 6.6.
const atHandleFID = 0x200

// entryIdentityAt takes the generation from the file system's handle. A birth
// time alone does not tell an entry from one made in the same clock tick with
// the same number.
func entryIdentityAt(parent int, path string, flags int) (string, error) {
	var stat unix.Stat_t
	if err := unix.Fstatat(parent, path, &stat, flags); err != nil {
		return "", err
	}
	for _, kind := range []int{0, atHandleFID} {
		if handle, _, err := unix.NameToHandleAt(parent, path, flags&unix.AT_EMPTY_PATH|kind); err == nil {
			return fmt.Sprintf("%d:%d:%s%d:%x", stat.Dev, stat.Ino, handleMark, handle.Type(), handle.Bytes()), nil
		}
	}
	var birth unix.Statx_t
	if err := unix.Statx(parent, path, flags, unix.STATX_BTIME, &birth); err == nil && birth.Mask&unix.STATX_BTIME != 0 {
		return fmt.Sprintf("%d:%d:%d:%d", stat.Dev, stat.Ino, birth.Btime.Sec, birth.Btime.Nsec), nil
	}
	// The change time cannot serve: a rename changes it.
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino), nil
}

func SameFilesystem(from, to string) (bool, error) {
	var a, b unix.Stat_t
	if err := unix.Lstat(from, &a); err != nil {
		return false, err
	}
	if err := unix.Stat(to, &b); err != nil {
		return false, err
	}
	return a.Dev == b.Dev, nil
}

// StatDevIno extracts the underlying OS device and inode pair from info when available.
func StatDevIno(info os.FileInfo) (dev, ino uint64, ok bool) {
	if info == nil {
		return 0, 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, 0, false
	}
	return uint64(st.Dev), st.Ino, true
}
