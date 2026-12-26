package sourcesnapshot

import "path"

// Comparison tells a file that was looked for from one that was not.
type Comparison struct {
	beforeGaps, afterGaps map[treePath]bool
	// hides is set when end could not observe a path that start may hold.
	hides bool
}

type treePath struct{ root, rel string }

// Compare reads what each generation left out.
func Compare(start, end Snapshot) Comparison {
	c := Comparison{beforeGaps: boundaryPaths(start.Boundaries), afterGaps: boundaryPaths(end.Boundaries)}
	for _, gap := range end.Unobserved() {
		c.hides = c.hides || !underGap(treePath{gap.RootPath, gap.Path}, c.beforeGaps)
	}
	return c
}

// Hides reports that end leaves unanswered whether a path of start changed.
func (c Comparison) Hides() bool { return c.hides }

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
		return !underGap(treePath{change.RootPath(), change.Path()}, c.beforeGaps)
	case change.After == nil:
		return !underGap(treePath{change.RootPath(), change.Path()}, c.afterGaps)
	default:
		return true
	}
}

func underGap(at treePath, gaps map[treePath]bool) bool {
	if len(gaps) == 0 {
		return false
	}
	for rel := at.rel; ; rel = path.Dir(rel) {
		if gaps[treePath{at.root, rel}] {
			return true
		}
		if rel == "." {
			return false
		}
	}
}
