//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd

package scratch

import "os"

// StatFingerprintFromInfo returns false on platforms without reliable ctime
// metadata so callers fall back to conservative digest verification.
func StatFingerprintFromInfo(os.FileInfo) (StatFingerprint, bool) {
	return StatFingerprint{}, false
}
