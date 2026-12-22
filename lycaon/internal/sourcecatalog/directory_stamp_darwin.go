//go:build darwin

package sourcecatalog

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// APFS on a local volume stamps times from this kernel's clock in
// nanoseconds; remote volumes take the server's clock and HFS+ keeps whole
// seconds.
func filesystemSharesKernelClock(path string) bool {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return false
	}
	return stat.Flags&unix.MNT_LOCAL != 0 && unix.ByteSliceToString(stat.Fstypename[:]) == "apfs"
}

func directoryStampOf(info os.FileInfo) DirectoryStamp {
	stamp := DirectoryStamp{Modified: info.ModTime().UnixNano()}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		stamp.Changed = stat.Ctimespec.Sec*1e9 + stat.Ctimespec.Nsec
	}
	return stamp
}

// entryChangeFloor is the earliest time an entry change would rewrite: adding,
// removing or renaming an entry sets both times to the same instant, so the
// stamp stays unmoved only when both already sit in that instant's step.
func entryChangeFloor(s DirectoryStamp) int64 {
	return min(s.Modified, s.Changed)
}

// APFS on a local volume stamps times from this kernel's clock in
// nanoseconds; remote volumes take the server's clock and HFS+ keeps whole
// seconds.
func filesystemSharesKernelClock(path string) bool {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return false
	}
	return stat.Flags&unix.MNT_LOCAL != 0 && unix.ByteSliceToString(stat.Fstypename[:]) == "apfs"
}
