//go:build unix

package fspath

import (
	"os"
	"syscall"
)

// LinkCount reports the filesystem hard-link count for info when available,
// falling back to 1 when the underlying Stat_t is absent.
func LinkCount(info os.FileInfo) uint64 {
	if info == nil {
		return 1
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 1
	}
	return uint64(st.Nlink) // #nosec G115 -- POSIX link count is non-negative.
}
