//go:build unix

package declindex

import (
	"fmt"
	"os"
	"syscall"
)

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
