//go:build linux

package session

import (
	"io/fs"
	"syscall"
)

func capturePathIdentity(info fs.FileInfo) (workspacePathIdentity, bool) {
	if info == nil {
		return workspacePathIdentity{}, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return workspacePathIdentity{}, false
	}
	return workspacePathIdentity{
		Dev:     uint64(st.Dev),
		Ino:     st.Ino,
		Mode:    uint32(info.Mode()),
		Size:    info.Size(),
		MtimeNS: info.ModTime().UnixNano(),
		CtimeNS: st.Ctim.Sec*1e9 + st.Ctim.Nsec,
	}, true
}
