//go:build linux

package scratch

import (
	"os"
	"syscall"
)

// StatFingerprintFromInfo extracts a full POSIX metadata fingerprint including
// ctime so in-place tampers that preserve mtime still invalidate the cache.
func StatFingerprintFromInfo(info os.FileInfo) (StatFingerprint, bool) {
	if info == nil {
		return StatFingerprint{}, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return StatFingerprint{}, false
	}
	return StatFingerprint{
		Dev:       uint64(st.Dev),
		Ino:       uint64(st.Ino),
		Size:      info.Size(),
		Mode:      info.Mode().Perm(),
		MtimeSec:  int64(st.Mtim.Sec),
		MtimeNsec: int64(st.Mtim.Nsec),
		CtimeSec:  int64(st.Ctim.Sec),
		CtimeNsec: int64(st.Ctim.Nsec),
	}, true
}
