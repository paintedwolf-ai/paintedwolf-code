//go:build !darwin && !linux

package session

import "io/fs"

func capturePathIdentity(info fs.FileInfo) (workspacePathIdentity, bool) {
	if info == nil {
		return workspacePathIdentity{}, false
	}
	return workspacePathIdentity{
		Mode:    uint32(info.Mode()),
		Size:    info.Size(),
		MtimeNS: info.ModTime().UnixNano(),
	}, true
}
