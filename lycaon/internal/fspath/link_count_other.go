//go:build !unix

package fspath

import "os"

// LinkCount reports 1 on platforms without POSIX Stat_t link counts.
func LinkCount(_ os.FileInfo) uint64 {
	return 1
}
