//go:build unix

package declindex

import (
	"fmt"
	"os"
	"syscall"
)

func fileDeviceID(info os.FileInfo) (uint64, bool) {
	if info == nil {
		return 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, false
	}
	return uint64(st.Dev), true
}

func fileIdentityKey(info os.FileInfo) string {
	if info == nil {
		return ""
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return ""
	}
	return fmt.Sprintf(":%x:%x", uint64(st.Dev), uint64(st.Ino))
}
