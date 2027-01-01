package sourceledger

import (
	"sort"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
)

// mergeBoundaries lists each boundary once, without what another observation covers.
func mergeBoundaries(sides ...[]sourcesnapshot.Boundary) []sourcesnapshot.Boundary {
	type identity struct {
		root, path string
		reason     sandbox.BoundaryReason
	}
	unique := make(map[identity]bool)
	var out []sourcesnapshot.Boundary
	for _, side := range sides {
		for _, boundary := range side {
			if boundary.Reason == sandbox.BoundaryScope && boundary.Detail == sourcescope.ReasonOmitted {
				continue
			}
			key := identity{boundary.RootPath, boundary.Path, boundary.Reason}
			if !unique[key] {
				unique[key] = true
				out = append(out, boundary)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}
