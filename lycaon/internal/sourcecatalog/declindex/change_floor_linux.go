//go:build linux

package declindex

import (
	"os"

	"golang.org/x/sys/unix"
)

// defaultChangeFloor asks for a read lease, which Linux refuses while the file
// has a writer or a shared writable mapping, even one whose descriptor is
// closed. Without either, a change needs a new open, and its first store stamps
// ctime from the coarse clock read here. The lease is dropped at once so that no
// other program waits for it.
func defaultChangeFloor(file *os.File) (int64, bool) {
	conn, err := file.SyscallConn()
	if err != nil {
		return 0, false
	}
	var now unix.Timespec
	quiet := false
	err = conn.Control(func(fd uintptr) {
		var fs unix.Statfs_t
		if unix.Fstatfs(int(fd), &fs) != nil || !measuredFileSystem(fileSystemName(int64(fs.Type))) {
			return
		}
		if unix.ClockGettime(unix.CLOCK_REALTIME_COARSE, &now) != nil {
			return
		}
		if _, err := unix.FcntlInt(fd, unix.F_SETLEASE, unix.F_RDLCK); err != nil {
			return
		}
		_, err := unix.FcntlInt(fd, unix.F_SETLEASE, unix.F_UNLCK)
		quiet = err == nil
	})
	return now.Nano(), err == nil && quiet
}

func fileSystemName(magic int64) string {
	switch magic {
	case unix.EXT4_SUPER_MAGIC:
		return "ext4"
	case unix.TMPFS_MAGIC:
		return "tmpfs"
	default:
		return ""
	}
}
