//go:build unix

package command

import (
	"os"
	"syscall"
)

type cmdOutputStatKey struct {
	dev     uint64
	ino     uint64
	size    int64
	modNano int64
	mode    os.FileMode
}

func cmdOutputStatKeyFromInfo(info os.FileInfo) (cmdOutputStatKey, bool) {
	if info == nil {
		return cmdOutputStatKey{}, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return cmdOutputStatKey{}, false
	}
	return cmdOutputStatKey{
		dev:     uint64(st.Dev),
		ino:     uint64(st.Ino),
		size:    info.Size(),
		modNano: info.ModTime().UnixNano(),
		mode:    info.Mode().Perm(),
	}, true
}
