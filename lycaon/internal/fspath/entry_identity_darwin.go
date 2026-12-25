//go:build darwin

package fspath

import (
	"fmt"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// EntryIdentity identifies an entry without following its final symbolic link.
func EntryIdentity(path string) (string, error) { return EntryIdentityAt(unix.AT_FDCWD, path) }

// EntryIdentityAt binds identity lookup to a held parent directory.
func EntryIdentityAt(parent int, path string) (string, error) {
	var stat unix.Stat_t
	if err := unix.Fstatat(parent, path, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return "", err
	}
	return identityOf(&stat)
}

// FileIdentity is EntryIdentity for an entry already held open.
func FileIdentity(file *os.File) (string, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &stat); err != nil {
		return "", err
	}
	return identityOf(&stat)
}

// identityOf names an entry on a volume that never gives a file number twice by
// its number and the volume. The birth time stands in on other volumes: it
// moves there only with the entry, while APFS and HFS+ set it back with an
// older modification time.
func identityOf(stat *unix.Stat_t) (string, error) {
	volume, err := numberKeepingVolume(stat.Dev)
	if err != nil {
		return "", err
	}
	if volume != "" {
		return fmt.Sprintf("%d:%d:%s:%s", stat.Dev, stat.Ino, volumeMark, volume), nil
	}
	return fmt.Sprintf("%d:%d:%d:%d", stat.Dev, stat.Ino, stat.Btim.Sec, stat.Btim.Nsec), nil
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
