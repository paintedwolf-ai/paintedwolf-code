//go:build unix

package pythonruntime

import (
	"io/fs"
	"syscall"
)

func fileNlink(info fs.FileInfo) uint64 {
	if info == nil {
		return 0
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return uint64(st.Nlink)
	}
	return 1
}
