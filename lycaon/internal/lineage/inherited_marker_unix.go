//go:build unix

package lineage

import "golang.org/x/sys/unix"

// InheritedMarker names the descriptor by which another engine tracks this
// process as a descendant of its launch, if there is one. The programs this
// process starts without a lineage of their own, such as the login shell, its
// helpers and unsandboxed commands, must keep it to stay attributable; a launch
// with a lineage puts its own marker in its place.
func InheritedMarker() []int {
	var stat unix.Stat_t
	if unix.Fstat(ChildFD, &stat) != nil || stat.Mode&unix.S_IFMT != unix.S_IFIFO {
		return nil
	}
	return []int{ChildFD}
}
