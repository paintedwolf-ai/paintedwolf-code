//go:build darwin || linux

package sessions

import (
	"os"

	"github.com/lycaon/lycaon/internal/descriptors"
	"golang.org/x/sys/unix"
)

// listingHandle consumes dir and returns a handle to the same directory.
// Root.Open files eagerly stat every entry. A duplicate uses native d_type
// and resolves unknown types via fstatat on the open directory. Only Name
// and Type are safe here: DirEntry.Info may issue a path-based lookup.
func listingHandle(dir *os.File) *os.File {
	lease, _ := descriptors.Process().TryAcquire(descriptors.Scan, 1)
	return duplicateListing(dir, lease)
}

func duplicateListing(dir *os.File, lease *descriptors.Lease) *os.File {
	if lease == nil {
		return dir
	}
	defer lease.Release()
	raw, err := dir.SyscallConn()
	if err != nil {
		return dir
	}
	fd := -1
	var dupErr error
	if err := raw.Control(func(original uintptr) {
		fd, dupErr = unix.FcntlInt(original, unix.F_DUPFD_CLOEXEC, 0)
	}); err != nil || dupErr != nil || fd < 0 {
		if dupErr == nil && fd >= 0 {
			_ = unix.Close(fd)
		}
		return dir
	}
	listing := os.NewFile(uintptr(fd), dir.Name())
	if listing == nil {
		_ = unix.Close(fd)
		return dir
	}
	_ = dir.Close()
	return listing
}
