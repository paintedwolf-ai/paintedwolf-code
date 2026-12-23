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

// darwinDeviceID preserves the exact sign-extended uint64(int32(dev)) bit
// pattern for Darwin stat_t.Dev without signed-to-unsigned overflow.
func darwinDeviceID(dev int32) uint64 {
	if dev < 0 {
		return ^uint64((^dev) & 0x7fffffff)
	}
	return uint64(dev)
}
