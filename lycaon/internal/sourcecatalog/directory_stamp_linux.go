//go:build linux

package sourcecatalog

import (
	"os"
	"syscall"

	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
)

func directoryStampOf(info os.FileInfo) DirectoryStamp {
	stamp := DirectoryStamp{Modified: info.ModTime().UnixNano()}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		stamp.Changed = stat.Ctim.Sec*1e9 + stat.Ctim.Nsec
	}
	return stamp
}

func fileStampOf(info os.FileInfo) declindex.FileStamp {
	stamp := declindex.FileStamp{Modified: info.ModTime().UnixNano()}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		stamp.Changed = stat.Ctim.Sec*1e9 + stat.Ctim.Nsec
		stamp.Device = uint64(stat.Dev)
		stamp.Inode = stat.Ino
	}
	return stamp
}
