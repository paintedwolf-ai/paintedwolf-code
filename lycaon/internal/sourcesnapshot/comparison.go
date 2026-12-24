package sourcesnapshot

import "path"

// Comparison tells a file that was looked for from one that was not.
type Comparison struct {
	beforeGaps, afterGaps map[treePath]bool
}

type treePath struct{ root, rel string }

// Compare reads what each generation left out.
func Compare(start, end Snapshot) Comparison {
	return Comparison{beforeGaps: boundaryPaths(start.Boundaries), afterGaps: boundaryPaths(end.Boundaries)}
}

func boundaryPaths(boundaries []Boundary) map[treePath]bool {
	if len(boundaries) == 0 {
		return nil
	}
	paths := make(map[treePath]bool, len(boundaries))
	for _, boundary := range boundaries {
		paths[treePath{boundary.RootPath, boundary.Path}] = true
	}
	return paths
}

// Observed reports that both sides of a change were looked for. An entry missing
// behind a boundary establishes neither creation nor deletion.
func (c Comparison) Observed(change Change) bool {
	switch {
	case change.Before == nil:
		return !underBoundary(change, c.beforeGaps)
	case change.After == nil:
		return !underBoundary(change, c.afterGaps)
	default:
		return true
	}
}

func underBoundary(change Change, gaps map[treePath]bool) bool {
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
