//go:build darwin

package fspath

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// FileChangeFloor cannot see writers: macOS refuses leases, and it moves ctime
// for a store through a mapping only when the program flushes or unmaps the
// file. While such changes are unflushed, a stored answer can be older than
// what a direct read of the file returns.
func FileChangeFloor(file *os.File) ChangeFloor {
	conn, err := file.SyscallConn()
	if err != nil {
		return ChangeFloor{}
	}
	floor := ChangeFloor{at: time.Now().UnixNano()}
	err = conn.Control(func(fd uintptr) {
		var fs unix.Statfs_t
		if unix.Fstatfs(int(fd), &fs) == nil {
			floor.known = measuredFileSystem(unix.ByteSliceToString(fs.Fstypename[:]))
		}
	})
	if err != nil {
		return ChangeFloor{}
	}
	return floor
}
