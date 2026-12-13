//go:build darwin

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
		Dev:         darwinDeviceID(st.Dev),
		Ino:         st.Ino,
		Mode:        uint32(info.Mode()),
		Size:        info.Size(),
		MtimeNS:     info.ModTime().UnixNano(),
		CtimeNS:     st.Ctimespec.Sec*1e9 + st.Ctimespec.Nsec,
		BirthtimeNS: st.Birthtimespec.Sec*1e9 + st.Birthtimespec.Nsec,
	}, true
}

func darwinDeviceID(dev int32) uint64 {
	if dev >= 0 {
		return uint64(dev)
	}
	if mag := -(int64(dev) + 1); mag >= 0 {
		return ^uint64(0) - uint64(mag)
	}
	return 0
}
