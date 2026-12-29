//go:build darwin || linux

package fspath

import (
	"io/fs"
	"math"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// OpenAllocationEntry holds the entry itself, including a final symlink,
// so FileIdentity and allocation metadata describe the same object.
func OpenAllocationEntry(path string) (*os.File, error) {
	fd, err := unix.Open(path, allocationOpenFlags|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func EntryAllocation(info fs.FileInfo) Allocation {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Blocks < 0 || stat.Blocks > math.MaxInt64/512 {
		return Allocation{}
	}
	return Allocation{Identity: AllocationIdentity{Device: uint64(stat.Dev), Inode: stat.Ino}, Bytes: stat.Blocks * 512, Links: uint64(stat.Nlink), Known: true}
}
