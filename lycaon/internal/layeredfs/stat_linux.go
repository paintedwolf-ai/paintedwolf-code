//go:build linux

package layeredfs

import (
	"fmt"
	"math"

	"golang.org/x/sys/unix"
)

func statMtime(st unix.Stat_t) (int64, int64) {
	return int64(st.Mtim.Sec), int64(st.Mtim.Nsec)
}

func statCtime(st unix.Stat_t) (int64, int64) {
	return int64(st.Ctim.Sec), int64(st.Ctim.Nsec)
}

func readSymlinkXattrAt(parentFD int, name string, stBefore unix.Stat_t) (map[string][]byte, error) {
	out, err := listXattrSymlinkProcPath(fmt.Sprintf("/proc/self/fd/%d/%s", parentFD, name))
	if err != nil {
		return nil, err
	}
	var stAfter unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &stAfter, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, err
	}
	if stAfter.Dev != stBefore.Dev || stAfter.Ino != stBefore.Ino || (stAfter.Mode&unix.S_IFMT) != unix.S_IFLNK {
		return nil, ErrSourceChangedDuringCapture
	}
	return out, nil
}

func statfsBlockSize(st *unix.Statfs_t) uint64 { return uint64(st.Bsize) } //nolint:gosec // A block size is positive.

func statNlink(st unix.Stat_t) uint32 {
	if st.Nlink > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(st.Nlink)
}

const missingAttribute = unix.ENODATA

// Linux has no attribute reads on O_PATH link descriptors. The caller
// holds the parent and checks the link identity around the no-follow reads.
func listXattrSymlinkProcPath(procPath string) (map[string][]byte, error) {
	return readAttributes(
		func(buf []byte) (int, error) { return unix.Llistxattr(procPath, buf) },
		func(key string, buf []byte) (int, error) { return unix.Lgetxattr(procPath, key, buf) },
	)
}
