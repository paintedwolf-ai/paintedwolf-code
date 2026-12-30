//go:build linux

package osrefusal

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func classifyEPERM(path string) Kind {
	if path != "" {
		if target := existingMetadataPath(path); target != "" {
			var fsStat unix.Statfs_t
			if err := unix.Statfs(target, &fsStat); err == nil && fsStat.Flags&unix.ST_RDONLY != 0 {
				return KindSystemProtection
			}
		}
	}
	return KindSystemRefused
}

func checkCreateInDir(parentDir string) (Refusal, bool) {
	var fsStat unix.Statfs_t
	if err := unix.Statfs(parentDir, &fsStat); err == nil && fsStat.Flags&unix.ST_RDONLY != 0 {
		return Refusal{Kind: KindSystemProtection, Path: parentDir, Errno: syscall.EROFS}, true
	}
	var st unix.Stat_t
	if err := unix.Lstat(parentDir, &st); err != nil {
		return Refusal{}, false
	}
	if !modePermitsCreate(st.Mode, st.Uid, st.Gid) {
		return Refusal{Kind: KindFilePermissions, Path: parentDir, Errno: syscall.EACCES}, true
	}
	return Refusal{}, false
}
