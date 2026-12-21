//go:build darwin

package sourcecatalog

import (
	"os"
	"syscall"

	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
)

func directoryStampOf(info os.FileInfo) DirectoryStamp {
	stamp := DirectoryStamp{Modified: info.ModTime().UnixNano()}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		stamp.Changed = stat.Ctimespec.Sec*1e9 + stat.Ctimespec.Nsec
	}
	return stamp
}

func fileStampOf(info os.FileInfo) declindex.FileStamp {
	stamp := declindex.FileStamp{Modified: info.ModTime().UnixNano()}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		stamp.Changed = stat.Ctimespec.Sec*1e9 + stat.Ctimespec.Nsec
		stamp.Device = uint64(stat.Dev)
		stamp.Inode = stat.Ino
	}
	return stamp
}
