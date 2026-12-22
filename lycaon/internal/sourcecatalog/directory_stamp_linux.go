//go:build linux

package sourcecatalog

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// Local filesystems that stamp times from this kernel's clock in
// nanoseconds. Remote filesystems take the server's clock, and coarse ones
// (FAT, exFAT, HFS+) truncate it, so neither is listed.
var kernelClockFilesystems = map[int64]struct{}{
	unix.EXT4_SUPER_MAGIC:      {},
	unix.XFS_SUPER_MAGIC:       {},
	unix.BTRFS_SUPER_MAGIC:     {},
	unix.TMPFS_MAGIC:           {},
	unix.OVERLAYFS_SUPER_MAGIC: {},
	unix.F2FS_SUPER_MAGIC:      {},
	unix.BCACHEFS_SUPER_MAGIC:  {},
	0x2fc12fc1:                 {}, // ZFS
}

func filesystemSharesKernelClock(path string) bool {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return false
	}
	_, ok := kernelClockFilesystems[int64(stat.Type)]
	return ok
}

func directoryStampOf(info os.FileInfo) DirectoryStamp {
	stamp := DirectoryStamp{Modified: info.ModTime().UnixNano()}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		stamp.Changed = stat.Ctim.Sec*1e9 + stat.Ctim.Nsec
	}
	return stamp
}

// entryChangeFloor is the earliest time an entry change would rewrite: adding,
// removing or renaming an entry sets both times to the same instant, so the
// stamp stays unmoved only when both already sit in that instant's step.
func entryChangeFloor(s DirectoryStamp) int64 {
	return min(s.Modified, s.Changed)
}

// Local filesystems that stamp times from this kernel's clock in
// nanoseconds. Remote filesystems take the server's clock, and coarse ones
// (FAT, exFAT, HFS+) truncate it, so neither is listed.
var kernelClockFilesystems = map[int64]struct{}{
	unix.EXT4_SUPER_MAGIC:      {},
	unix.XFS_SUPER_MAGIC:       {},
	unix.BTRFS_SUPER_MAGIC:     {},
	unix.TMPFS_MAGIC:           {},
	unix.OVERLAYFS_SUPER_MAGIC: {},
	unix.F2FS_SUPER_MAGIC:      {},
	unix.BCACHEFS_SUPER_MAGIC:  {},
	0x2fc12fc1:                 {}, // ZFS
}

func filesystemSharesKernelClock(path string) bool {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return false
	}
	_, ok := kernelClockFilesystems[int64(stat.Type)]
	return ok
}
