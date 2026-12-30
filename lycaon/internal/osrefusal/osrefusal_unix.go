//go:build darwin || linux

package osrefusal

import (
	"os"
	"slices"
)

func modePermitsCreate(mode, uid, gid uint32) bool {
	euid := os.Geteuid()
	if euid == 0 {
		return true
	}
	if euid > 0 && int64(uid) == int64(euid) {
		return mode&0o300 == 0o300
	}
	if inGroup(gid) {
		return mode&0o030 == 0o030
	}
	return mode&0o003 == 0o003
}

func inGroup(gid uint32) bool {
	if os.Getegid() == int(gid) {
		return true
	}
	groups, err := os.Getgroups()
	if err != nil {
		return false
	}
	return slices.Contains(groups, int(gid))
}
