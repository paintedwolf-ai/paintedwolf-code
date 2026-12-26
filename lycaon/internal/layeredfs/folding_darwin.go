//go:build darwin

package layeredfs

import (
	"strings"

	"golang.org/x/sys/unix"
)

const pathconfCaseSensitive = 11 // _PC_CASE_SENSITIVE

// KnownNameFolding reads how the filesystem holding dir compares names, and whether it says so. APFS
// and HFS+ compare composed and decomposed names as one; whether case matters is the volume's own
// answer.
func KnownNameFolding(dir string) (NameFolding, bool) {
	var folding NameFolding
	sensitive, caseErr := unix.Pathconf(dir, pathconfCaseSensitive)
	if caseErr == nil {
		folding.Case = sensitive == 0
	}
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err == nil {
		switch strings.TrimRight(string(st.Fstypename[:]), "\x00") {
		case "apfs", "hfs":
			folding.Unicode = true
			return folding, caseErr == nil
		}
	}
	return folding, false
}
