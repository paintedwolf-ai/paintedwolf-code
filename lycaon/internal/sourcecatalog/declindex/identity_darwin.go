//go:build darwin

package declindex

import (
	"os"
	"syscall"
)

func fileIdentity(info os.FileInfo) (dev, ino uint64) {
	if info == nil {
		return 0, 0
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(stat.Dev), stat.Ino
	}
	return 0, 0
}
