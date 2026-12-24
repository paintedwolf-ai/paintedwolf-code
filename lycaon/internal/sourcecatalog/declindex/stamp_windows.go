//go:build windows

package declindex

import (
	"os"
	"syscall"
)

// FileStampOf returns the times that a file's revision is known by. Windows
// keeps no change time; the creation time tells a recreated file from the one
// that was read.
func FileStampOf(info os.FileInfo) FileStamp {
	stamp := FileStamp{Modified: info.ModTime().UnixNano()}
	if attributes, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
		stamp.Changed = attributes.CreationTime.Nanoseconds()
	}
	return stamp
}
