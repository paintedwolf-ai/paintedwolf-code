//go:build linux

package layeredfs

import (
	"golang.org/x/sys/unix"
)

const (
	fsCasefoldFlag  = 0x40000000 // FS_CASEFOLD_FL
	msdosSuperMagic = 0x4d44
	exfatSuperMagic = 0x2011bab0
	f2fsSuperMagic  = 0xf2f52010
)

// KnownNameFolding reads how the folder dir compares names, and whether its filesystem says so. A
// casefold folder folds case and Unicode forms, each folder for itself; the FAT family folds case.
// Others, such as network and overlay filesystems, compare names as something else decides.
func KnownNameFolding(dir string) (NameFolding, bool) {
	var folding NameFolding
	if fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0); err == nil {
		if flags, err := unix.IoctlGetUint32(fd, unix.FS_IOC_GETFLAGS); err == nil && flags&fsCasefoldFlag != 0 {
			folding = NameFolding{Case: true, Unicode: true}
		}
		_ = unix.Close(fd)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return folding, false
	}
	switch uint32(st.Type) { //nolint:gosec // Filesystem magic numbers are 32-bit values.
	case msdosSuperMagic, exfatSuperMagic:
		folding.Case = true
		return folding, true
	case unix.EXT4_SUPER_MAGIC, unix.TMPFS_MAGIC, unix.BTRFS_SUPER_MAGIC, f2fsSuperMagic:
		return folding, true
	default:
		return folding, false
	}
}
