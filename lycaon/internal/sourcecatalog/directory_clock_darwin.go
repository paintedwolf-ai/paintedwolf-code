//go:build darwin

package sourcecatalog

import "golang.org/x/sys/unix"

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
