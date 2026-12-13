//go:build !unix

package outputviews

import "os"

type fileStatKey struct {
	size    int64
	modNano int64
	mode    os.FileMode
}

func statKeyFromInfo(info os.FileInfo) (fileStatKey, bool) {
	if info == nil {
		return fileStatKey{}, false
	}
	return fileStatKey{
		size:    info.Size(),
		modNano: info.ModTime().UnixNano(),
		mode:    info.Mode().Perm(),
	}, true
}
