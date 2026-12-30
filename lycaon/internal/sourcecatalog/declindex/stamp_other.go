//go:build !linux && !darwin

package declindex

import "os"

func defaultFileStamp(info os.FileInfo) FileStamp {
	mod := info.ModTime().UnixNano()
	return FileStamp{Modified: mod, Changed: mod}
}
