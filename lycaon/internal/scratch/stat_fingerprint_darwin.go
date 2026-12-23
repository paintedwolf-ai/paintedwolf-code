//go:build darwin || freebsd || netbsd || openbsd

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
		Dev:       uint64(st.Dev), //nolint:gosec // An opaque device identity, compared only with itself.
		Ino:       uint64(st.Ino),
		Size:      info.Size(),
		Mode:      info.Mode().Perm(),
		MtimeSec:  int64(st.Mtimespec.Sec),
		MtimeNsec: int64(st.Mtimespec.Nsec),
		CtimeSec:  int64(st.Ctimespec.Sec),
		CtimeNsec: int64(st.Ctimespec.Nsec),
	}, true
}
