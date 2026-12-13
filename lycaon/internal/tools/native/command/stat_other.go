//go:build !unix

package command

import "os"

type cmdOutputStatKey struct {
	size    int64
	modNano int64
	mode    os.FileMode
}

func cmdOutputStatKeyFromInfo(info os.FileInfo) (cmdOutputStatKey, bool) {
	if info == nil {
		return cmdOutputStatKey{}, false
	}
	return cmdOutputStatKey{
		size:    info.Size(),
		modNano: info.ModTime().UnixNano(),
		mode:    info.Mode().Perm(),
	}, true
}
