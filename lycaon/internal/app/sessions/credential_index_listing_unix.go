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

// Reserve one additional parent descriptor during descent, after closing
// the listing (and Darwin's DIR stream). With no capacity, use Root only.
func leaseWalkParent() *descriptors.Lease {
	lease, _ := descriptors.Process().TryAcquire(descriptors.Scan, 1)
	return lease
}

// name has already been validated as a single non-dot component.
// The opened handle must match the non-following Lstat before enumeration.
func openChildListing(parent *os.File, name string) (*os.File, error) {
	// O_DIRECTORY rejects FIFO replacements. Setting O_NONBLOCK on the
	// descriptor would make os.NewFile register directories for polling.
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: name, Err: err}
	}
	file := os.NewFile(uintptr(fd), name)
	if file == nil {
		_ = unix.Close(fd)
		return nil, os.ErrInvalid
	}
	return file, nil
}
