//go:build !windows

package declindex

import (
	"os"

	"github.com/lycaon/lycaon/internal/fspath"
)

// FileStampOf returns the times and identity that a file's revision is known by.
func FileStampOf(info os.FileInfo) FileStamp {
	seen := fspath.ObserveFile(info)
	return FileStamp{Modified: info.ModTime().UnixNano(), Changed: seen.Changed, Device: seen.Identity.Device, Inode: seen.Identity.Inode}
}
