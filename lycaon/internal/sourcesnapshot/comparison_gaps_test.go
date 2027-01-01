package sourcesnapshot

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
)

// A window's start may move to end only when end answers for every path that
// start may hold: each place end could not observe was already left out at start.
func TestComparisonHidesWhatOnlyTheEndCouldNotObserve(t *testing.T) {
	var places []Boundary
	for _, root := range []string{"/a", "/b"} {
		for _, rel := range []string{".", "dir", "dir/file", "dirt"} {
			for _, reason := range []sandbox.BoundaryReason{sandbox.BoundaryScope, sandbox.BoundaryUnreadable} {
				places = append(places, Boundary{RootPath: root, Path: rel, Reason: reason})
			}
		}
	}
	sets := [][]Boundary{nil}
	for i, first := range places {
		sets = append(sets, []Boundary{first})
		for _, second := range places[i+1:] {
			if first.RootPath != second.RootPath || first.Path != second.Path {
				sets = append(sets, []Boundary{first, second})
			}
		}
	}
	leavesOut := func(gap, place Boundary) bool {
		return gap.RootPath == place.RootPath &&
			(gap.Path == "." || gap.Path == place.Path || strings.HasPrefix(place.Path, gap.Path+"/"))
	}
	for _, start := range sets {
		for _, end := range sets {
			want := false
			for _, place := range end {
				known := true
				for _, gap := range start {
					known = known && !leavesOut(gap, place)
				}
				want = want || known && place.Reason != sandbox.BoundaryScope
			}
			if got := Compare(Snapshot{Boundaries: start}, Snapshot{Boundaries: end}).Hides(); got != want {
				t.Fatalf("start leaves out %+v, end %+v: hides = %t, want %t", start, end, got, want)
			}
		}
	}
}
