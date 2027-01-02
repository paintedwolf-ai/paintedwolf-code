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
	if err := unix.Faccessat(unix.AT_FDCWD, parentDir, unix.W_OK|unix.X_OK, unix.AT_EACCESS); err != nil {
		return Classify(err, parentDir)
	}
	return Refusal{}, false
}
