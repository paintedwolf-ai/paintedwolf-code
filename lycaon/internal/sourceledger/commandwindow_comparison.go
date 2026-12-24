package sourceledger

import (
	"path"
	"sort"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
)

// snapshotComparison tells a file that was looked for from one that was not.
type snapshotComparison struct {
	start, end            sourcesnapshot.Snapshot
	beforeGaps, afterGaps map[treePath]bool
}

type treePath struct{ root, rel string }

func compareSnapshots(start, end sourcesnapshot.Snapshot) snapshotComparison {
	return snapshotComparison{start: start, end: end, beforeGaps: boundaryPaths(start.Boundaries), afterGaps: boundaryPaths(end.Boundaries)}
}

func boundaryPaths(boundaries []sourcesnapshot.Boundary) map[treePath]bool {
	if len(boundaries) == 0 {
		return nil
	}
	paths := make(map[treePath]bool, len(boundaries))
	for _, boundary := range boundaries {
		paths[treePath{boundary.RootPath, boundary.Path}] = true
	}
	return paths
}

// An entry missing behind a boundary does not establish creation or deletion.
func (c snapshotComparison) observed(change sourcesnapshot.Change) bool {
	switch {
	case change.Before == nil:
		return !underBoundary(change, c.beforeGaps)
	case change.After == nil:
		return !underBoundary(change, c.afterGaps)
	default:
		return true
	}
}

func underBoundary(change sourcesnapshot.Change, gaps map[treePath]bool) bool {
	if len(gaps) == 0 {
		return false
	}
	for rel := change.Path(); ; rel = path.Dir(rel) {
		if gaps[treePath{change.RootPath(), rel}] {
			return true
		}
		if rel == "." {
			return false
		}
	}
}

func (c snapshotComparison) boundaries() []sourcesnapshot.Boundary {
	return mergeBoundaries(c.start.Boundaries, c.end.Boundaries)
}

// mergeBoundaries lists each boundary once, without what another observation covers.
func mergeBoundaries(sides ...[]sourcesnapshot.Boundary) []sourcesnapshot.Boundary {
	type identity struct {
		at     treePath
		reason sandbox.BoundaryReason
	}
	unique := make(map[identity]bool)
	var out []sourcesnapshot.Boundary
	for _, side := range sides {
		for _, boundary := range side {
			if boundary.Reason == sandbox.BoundaryScope && boundary.Detail == sourcescope.ReasonOmitted {
				continue
			}
			key := identity{treePath{boundary.RootPath, boundary.Path}, boundary.Reason}
			if !unique[key] {
				unique[key] = true
				out = append(out, boundary)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}
