//go:build linux

package linuxsandbox

import (
	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/pathrule"
)

// ruledName is the place a rule names and keeps closed for access when the file
// at name below dirfd is that same file under another name. An empty name is
// what dirfd itself holds. A pattern names no one file to compare with.
func (f creationFloors) ruledName(dirfd int, name string, access pathrule.Access) string {
	if len(f.rules) == 0 {
		return ""
	}
	var here unix.Stat_t
	flags := unix.AT_SYMLINK_NOFOLLOW
	if name == "" {
		flags |= unix.AT_EMPTY_PATH
	}
	if unix.Fstatat(dirfd, name, &here, flags) != nil || here.Nlink < 2 || here.Mode&unix.S_IFMT == unix.S_IFDIR {
		return ""
	}
	for _, rule := range f.rules {
		place := rule.Exact()
		if place == "" || !rule.Holds(place, access) {
			continue
		}
		var ruled unix.Stat_t
		if unix.Lstat(place, &ruled) == nil && ruled.Dev == here.Dev && ruled.Ino == here.Ino {
			return place
		}
	}
	return ""
}

func ruledRefusal(operation, path string) pathResult {
	return pathResult{Errno: int(unix.EACCES), Refusal: &Refusal{Operation: operation, Target: path}}
}
