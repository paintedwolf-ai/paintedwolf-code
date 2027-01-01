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
type Gaps map[treePath]sandbox.BoundaryReason

type treePath struct{ root, rel string }

// Compare reads what each generation left out.
func Compare(start, end Snapshot) Comparison {
	c := Comparison{before: start.Gaps(), after: end.Gaps()}
	for _, gap := range end.Unobserved() {
		_, covered := c.before.over(gap.RootPath, gap.Path)
		c.hides = c.hides || !covered
	}
	return c
}

// Hides reports that end leaves unanswered whether a path of start changed.
func (c Comparison) Hides() bool { return c.hides }

// Gaps lists what the generation left out.
func (s Snapshot) Gaps() Gaps { return GapsOf(s.Boundaries) }

// ReadGaps loads what a stored generation left out.
func ReadGaps(ctx context.Context, q *db.Queries, snapshotID string) (Gaps, error) {
	boundaries, err := readBoundaries(ctx, q, snapshotID)
	return GapsOf(boundaries), err
}

func GapsOf(boundaries []Boundary) Gaps {
	if len(boundaries) == 0 {
		return nil
	}
	gaps := make(Gaps, len(boundaries))
	for _, boundary := range boundaries {
		gaps[treePath{boundary.RootPath, boundary.Path}] = boundary.Reason
	}
	return gaps
}

// over returns the reason of the closest gap at or above rel.
func (g Gaps) over(rootPath, rel string) (sandbox.BoundaryReason, bool) {
	if len(g) == 0 {
		return "", false
	}
	for ; ; rel = path.Dir(rel) {
		if reason, found := g[treePath{rootPath, rel}]; found {
			return reason, true
		}
		if rel == "." || rel == "/" {
			return "", false
		}
	}
}

// Unread reports that nothing is known about rel. A file the project's scope
// excludes is left out on purpose, so nothing about it is missing.
func (g Gaps) Unread(rootPath, rel string) bool {
	reason, found := g.over(rootPath, rel)
	return found && unobserved(reason)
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
	_, hidden := gaps.over(change.RootPath(), change.Path())
	return !hidden
}
