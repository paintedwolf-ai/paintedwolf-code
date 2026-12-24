//go:build unix

package workspace

import (
	"os"
	"syscall"
)

func privateFile(_ string, info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && stat.Nlink == 1
}
