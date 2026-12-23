//go:build darwin

package declindex

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// defaultChangeFloor cannot see writers: macOS refuses leases, and it moves
// ctime for a store through a mapping only when the program flushes or unmaps
// the file. While such changes are unflushed, a stored row can be older than
// what a direct read of the file returns.
func defaultChangeFloor(file *os.File) (int64, bool) {
	conn, err := file.SyscallConn()
	if err != nil {
		return 0, false
	}
	now := time.Now().UnixNano()
	measured := false
	err = conn.Control(func(fd uintptr) {
		var fs unix.Statfs_t
		if unix.Fstatfs(int(fd), &fs) == nil {
			measured = measuredFileSystem(unix.ByteSliceToString(fs.Fstypename[:]))
		}
	})
	return now, err == nil && measured
}
