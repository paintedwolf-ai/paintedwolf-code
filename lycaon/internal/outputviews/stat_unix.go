//go:build unix

package outputviews

import (
	"os"
	"syscall"
)

type fileStatKey struct {
	dev     uint64
	ino     uint64
	size    int64
	modNano int64
	mode    os.FileMode
}

func statKeyFromInfo(info os.FileInfo) (fileStatKey, bool) {
	if info == nil {
		return fileStatKey{}, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return fileStatKey{}, false
	}
	return fileStatKey{
		dev:     uint64(st.Dev),
		ino:     uint64(st.Ino),
		size:    info.Size(),
		modNano: info.ModTime().UnixNano(),
		mode:    info.Mode().Perm(),
	}, true
}
