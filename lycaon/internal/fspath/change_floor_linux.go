//go:build linux

package fspath

import (
	"os"

	"golang.org/x/sys/unix"
)

// FileChangeFloor asks for a read lease, which Linux refuses while the file
// has a writer or a shared writable mapping, even one whose descriptor is
// closed. Without either, a change needs a new open, and its first store stamps
// ctime from the coarse clock read here. The lease is dropped at once so that no
// other program waits for it.
func FileChangeFloor(file *os.File) ChangeFloor {
	return changeFloor(file, func(fd uintptr) bool {
		if _, err := unix.FcntlInt(fd, unix.F_SETLEASE, unix.F_RDLCK); err != nil {
			return false
		}
		_, err := unix.FcntlInt(fd, unix.F_SETLEASE, unix.F_UNLCK)
		return err == nil
	})
}

// FolderChangeFloor covers adding, removing and renaming a folder's entries.
// Those are system calls that always stamp ctime, so no writer can hide.
func FolderChangeFloor(folder *os.File) ChangeFloor {
	return changeFloor(folder, func(uintptr) bool { return true })
}

func changeFloor(entry *os.File, quiet func(fd uintptr) bool) ChangeFloor {
	conn, err := entry.SyscallConn()
	if err != nil {
		return ChangeFloor{}
	}
	var floor ChangeFloor
	err = conn.Control(func(fd uintptr) {
		var fs unix.Statfs_t
		if unix.Fstatfs(int(fd), &fs) != nil || !measuredFileSystem(fileSystemName(int64(fs.Type))) {
			return
		}
		var now unix.Timespec
		if unix.ClockGettime(unix.CLOCK_REALTIME_COARSE, &now) != nil {
			return
		}
		floor = ChangeFloor{at: now.Nano(), known: quiet(fd)}
	})
	if err != nil {
		return ChangeFloor{}
	}
	return floor
}

func fileSystemName(magic int64) string {
	switch magic {
	case unix.EXT4_SUPER_MAGIC:
		return "ext4"
	case unix.TMPFS_MAGIC:
		return "tmpfs"
	case unix.BTRFS_SUPER_MAGIC:
		return "btrfs"
	case unix.XFS_SUPER_MAGIC:
		return "xfs"
	default:
		return ""
	}
}
