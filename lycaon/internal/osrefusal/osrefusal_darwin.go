//go:build darwin

package osrefusal

import (
	"os"
	"slices"
	"syscall"

	"golang.org/x/sys/unix"
)

const darwinSystemProtectedFlags = unix.UF_IMMUTABLE | unix.SF_IMMUTABLE | unix.SF_RESTRICTED

func classifyEPERM(path string) Kind {
	if path == "" {
		return KindSystemRefused
	}
	target := existingMetadataPath(path)
	if target == "" {
		return KindSystemRefused
	}
	var st unix.Stat_t
	if err := unix.Lstat(target, &st); err != nil {
		return KindSystemRefused
	}
	if st.Flags&darwinSystemProtectedFlags != 0 {
		return KindSystemProtection
	}
	var fsStat unix.Statfs_t
	if err := unix.Statfs(target, &fsStat); err == nil && fsStat.Flags&unix.MNT_RDONLY != 0 {
		return KindSystemProtection
	}
	return KindOSPrivacy
}

func checkCreateInDir(parentDir string) (Refusal, bool) {
	var fsStat unix.Statfs_t
	if err := unix.Statfs(parentDir, &fsStat); err == nil && fsStat.Flags&unix.MNT_RDONLY != 0 {
		return Refusal{Kind: KindSystemProtection, Path: parentDir, Errno: syscall.EROFS}, true
	}
	var st unix.Stat_t
	if err := unix.Lstat(parentDir, &st); err != nil {
		return Refusal{}, false
	}
	if st.Flags&darwinSystemProtectedFlags != 0 {
		return Refusal{Kind: KindSystemProtection, Path: parentDir, Errno: syscall.EPERM}, true
	}
	if !modePermitsCreate(st.Mode, st.Uid, st.Gid) {
		return Refusal{Kind: KindFilePermissions, Path: parentDir, Errno: syscall.EACCES}, true
	}
	return Refusal{}, false
}

func modePermitsCreate(mode uint16, uid, gid uint32) bool {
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
