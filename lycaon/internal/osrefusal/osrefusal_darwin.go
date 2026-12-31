//go:build darwin

package osrefusal

import (
	"syscall"

	"golang.org/x/sys/unix"
)

const darwinSystemProtectedFlags = unix.SF_IMMUTABLE | unix.SF_RESTRICTED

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
	if st.Flags&unix.UF_IMMUTABLE != 0 {
		return KindFilePermissions
	}
	var fsStat unix.Statfs_t
	if err := unix.Statfs(target, &fsStat); err == nil && fsStat.Flags&unix.MNT_RDONLY != 0 {
		return KindSystemProtection
	}
	return KindSystemRefused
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
	if st.Flags&unix.UF_IMMUTABLE != 0 {
		return Refusal{Kind: KindFilePermissions, Path: parentDir, Errno: syscall.EPERM}, true
	}
	if err := unix.Faccessat(unix.AT_FDCWD, parentDir, unix.W_OK|unix.X_OK, unix.AT_EACCESS); err != nil {
		return Classify(err, parentDir)
	}
	return Refusal{}, false
}
