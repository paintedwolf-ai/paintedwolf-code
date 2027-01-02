//go:build darwin

package declindex

import (
	"os"
	"syscall"
)

func defaultFileStamp(info os.FileInfo) FileStamp {
	stamp := FileStamp{
		Modified: info.ModTime().UnixNano(),
		Changed:  info.ModTime().UnixNano(),
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		stamp.Changed = stat.Ctimespec.Sec*1e9 + stat.Ctimespec.Nsec
		stamp.Device = uint64(stat.Dev)
		stamp.Inode = stat.Ino
	}
	return stamp
}
