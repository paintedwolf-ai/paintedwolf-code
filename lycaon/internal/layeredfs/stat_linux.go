//go:build linux

package layeredfs

import (
	"bytes"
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
	procPath := fmt.Sprintf("/proc/self/fd/%d/%s", parentFD, name)
	out, err := listXattrSymlinkProcPath(procPath)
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

func listXattrSymlinkProcPath(procPath string) (map[string][]byte, error) {
	size, err := unix.Llistxattr(procPath, nil)
	if err != nil {
		if isIgnorableXattrErr(err) {
			return nil, nil
		}
		return nil, err
	}
	if size <= 0 {
		return nil, nil
	}
	buf := make([]byte, size)
	size, err = unix.Llistxattr(procPath, buf)
	if err != nil {
		if isIgnorableXattrErr(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make(map[string][]byte)
	for _, raw := range bytes.Split(buf[:size], []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		attr := string(raw)
		vSize, gErr := unix.Lgetxattr(procPath, attr, nil)
		if gErr != nil {
			if isIgnorableXattrErr(gErr) {
				continue
			}
			return nil, gErr
		}
		if vSize <= 0 {
			out[attr] = []byte{}
			continue
		}
		val := make([]byte, vSize)
		vSize, gErr = unix.Lgetxattr(procPath, attr, val)
		if gErr != nil {
			if isIgnorableXattrErr(gErr) {
				continue
			}
			return nil, gErr
		}
		out[attr] = val[:vSize]
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}
