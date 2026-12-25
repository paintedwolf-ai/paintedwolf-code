package sourcesnapshot

import (
	"context"
	"path"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// Comparison tells a file that was looked for from one that was not.
type Comparison struct {
	before, after Gaps
	// hides is set when end could not observe a path that start may hold.
	hides bool
}

// Gaps are the paths one generation left out.
type Gaps map[treePath]Boundary

type treePath struct{ root, rel string }

// Compare reads what each generation left out.
func Compare(start, end Snapshot) Comparison {
	c := Comparison{before: start.Gaps(), after: end.Gaps()}
	for _, gap := range end.Unobserved() {
		_, covered := c.before.Over(gap.RootPath, gap.Path)
		c.hides = c.hides || !covered
	}
	return c
}

// Hides reports that end leaves unanswered whether a path of start changed.
func (c Comparison) Hides() bool { return c.hides }

func (s Snapshot) Gaps() Gaps { return gapsOf(s.Boundaries) }

// ReadGaps loads what a stored generation left out; nothing for one that is not stored.
func ReadGaps(ctx context.Context, q *db.Queries, snapshotID string) (Gaps, error) {
	boundaries, err := readBoundaries(ctx, q, snapshotID)
	return gapsOf(boundaries), err
}

func gapsOf(boundaries []Boundary) Gaps {
	if len(boundaries) == 0 {
		return nil
	}
	gaps := make(Gaps, len(boundaries))
	for _, boundary := range boundaries {
		gaps[treePath{boundary.RootPath, boundary.Path}] = boundary
	}
	return gaps
}

// Over returns the closest boundary at or above rel.
func (g Gaps) Over(rootPath, rel string) (Boundary, bool) {
	if len(g) == 0 {
		return Boundary{}, false
	}
	for ; ; rel = path.Dir(rel) {
		if boundary, found := g[treePath{rootPath, rel}]; found {
			return boundary, true
		}
		if rel == "." || rel == "/" {
			return Boundary{}, false
		}
	}
}

// Unread returns the boundary that keeps rel from being known. A file the
// project's scope excludes is left out on purpose, so nothing about it is missing.
func (g Gaps) Unread(rootPath, rel string) (Boundary, bool) {
	boundary, found := g.Over(rootPath, rel)
	return boundary, found && boundary.Reason != sandbox.BoundaryScope
}

// Observed reports that both sides of a change were looked for. An entry missing
// behind a boundary establishes neither creation nor deletion.
func (c Comparison) Observed(change Change) bool {
	gaps := c.after
	switch {
	case change.Before == nil:
		gaps = c.before
	case change.After != nil:
		return true
	}
	_, hidden := gaps.Over(change.RootPath(), change.Path())
	return !hidden
}
