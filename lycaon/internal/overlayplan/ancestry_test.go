package overlayplan_test

import (
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

const planned = "sess-1"

type stacked struct {
	id, base string
	status   api.WorkerMergeStatus
	paths    []string
}

func plan(results []stacked, src overlayplan.Sources) map[string]overlayplan.Entry {
	var tasks []api.WorkerTask
	src.Latest = map[string]overlayplan.LatestResult{}
	for _, r := range results {
		tasks = append(tasks, api.WorkerTask{
			ID: r.id, ParentSessionID: planned, Status: api.WorkerStatusComplete, MergeStatus: r.status, WorkspaceRoot: "/branches/" + r.id,
			Scope:  &api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: r.base},
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: r.paths}},
		})
		src.Latest[r.id] = overlayplan.LatestResult{Handle: r.id}
	}
	built := overlayplan.Build(planned, tasks, src)
	out := map[string]overlayplan.Entry{}
	for _, e := range built.Entries {
		out[e.Handle] = e
	}
	for i, handle := range built.Sequence {
		if out[handle].Position != i+1 {
			panic("the sequence and the positions disagree")
		}
	}
	return out
}

const pending, merged = api.WorkerMergeStatusPending, api.WorkerMergeStatusMerged

func TestALandedSharedAncestorIsPlannedOnce(t *testing.T) {
	for _, status := range []api.WorkerMergeStatus{pending, merged} {
		got := plan([]stacked{{id: "root", status: status}, {id: "left", base: "root", status: pending}, {id: "right", base: "root", status: pending}}, overlayplan.Sources{})
		_, listed := got["root"]
		if listed != (status == pending) || got["left"].Position == 0 || got["right"].Position == 0 {
			t.Fatalf("%s ancestor: %+v", status, got)
		}
		if listed && (got["root"].Position > got["left"].Position || got["root"].Position > got["right"].Position) {
			t.Fatalf("a result is placed before what it builds on: %+v", got)
		}
	}
}

func TestRefusedAncestryTakesNoPosition(t *testing.T) {
	rejectsBase := func(task api.WorkerTask) bool { return task.ID != "base" }
	for name, tc := range map[string]struct {
		results []stacked
		src     overlayplan.Sources
		refused map[string]overlayplan.Refusal
	}{
		"cycle": {
			results: []stacked{{id: "a", base: "c", status: pending}, {id: "b", base: "a", status: pending}, {id: "c", base: "b", status: pending}, {id: "free", status: pending}},
			refused: map[string]overlayplan.Refusal{"a": overlayplan.RefusedCycle, "b": overlayplan.RefusedCycle, "c": overlayplan.RefusedCycle},
		},
		"absent parent": {
			results: []stacked{{id: "a", base: "missing", status: pending}, {id: "free", status: pending}},
			refused: map[string]overlayplan.Refusal{"a": overlayplan.RefusedParent},
		},
		"rejected parent": {
			results: []stacked{{id: "base", status: api.WorkerMergeStatusRejected}, {id: "a", base: "base", status: pending}, {id: "free", status: pending}},
			refused: map[string]overlayplan.Refusal{"a": overlayplan.RefusedParent},
		},
		"unreadable parent": {
			results: []stacked{{id: "base", status: pending}, {id: "a", base: "base", status: pending}, {id: "b", base: "a", status: pending}, {id: "free", status: pending}},
			src:     overlayplan.Sources{Accepts: rejectsBase},
			refused: map[string]overlayplan.Refusal{"a": overlayplan.RefusedIncompatible, "b": overlayplan.RefusedIncompatible},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := plan(tc.results, tc.src)
			for id, e := range got {
				if e.Refusal != tc.refused[id] || e.Promotable() != (tc.refused[id] == "") {
					t.Fatalf("%s = %+v, want refusal %q", id, e, tc.refused[id])
				}
				if e.Refusal != overlayplan.RefusedCycle {
					continue
				}
				for other := range tc.refused {
					if other != id && !slices.Contains(e.BlockedBy, other) {
						t.Fatalf("%s does not name %s in %v", id, other, e.BlockedBy)
					}
				}
			}
		})
	}
}

// Over random stacks and previews, everything placed follows what it builds
// on, and anything without a place names what holds it.
func TestPlacedResultsFollowTheirAncestry(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for range 500 {
		var results []stacked
		blocked := map[string][]string{}
		for i := range 2 + rng.IntN(6) {
			r := stacked{id: "r" + strconv.Itoa(i), status: pending}
			if i > 0 && rng.IntN(2) == 0 {
				r.base = "r" + strconv.Itoa(rng.IntN(i))
			}
			if i > 0 && rng.IntN(3) == 0 {
				blocked[r.id] = []string{"r" + strconv.Itoa(rng.IntN(i))}
			}
			results = append(results, r)
		}
		got := plan(results, overlayplan.Sources{Preview: func(id string) (overlayplan.PreviewSnapshot, bool) {
			return overlayplan.PreviewSnapshot{BlockedBy: blocked[id]}, true
		}})
		for _, r := range results {
			e := got[r.id]
			if r.base != "" && e.Position > 0 && (got[r.base].Position == 0 || got[r.base].Position > e.Position) {
				t.Fatalf("%s is placed before %s in %+v", r.id, r.base, got)
			}
			if e.Position == 0 && len(e.BlockedBy)+len(e.After) == 0 {
				t.Fatalf("%s has no place and nothing holds it: %+v", r.id, got)
			}
		}
	}
}

func TestResultsShareOnlyTheFilesBothChange(t *testing.T) {
	roots := func(api.WorkerTask) []projectroot.RootRef {
		return []projectroot.RootRef{{ID: "one", Label: "one", Path: "/one", IsPrimary: true}, {ID: "two", Label: "two", Path: "/two"}}
	}
	overlaps := func(first, second []string) int {
		task := func(id string, paths []string) api.WorkerTask {
			return api.WorkerTask{ID: id, ParentSessionID: planned, Status: api.WorkerStatusComplete, MergeStatus: pending, WorkspaceRoot: "/branches/" + id,
				Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: paths}}}
		}
		return len(overlayplan.Build(planned, []api.WorkerTask{task("a", first), task("b", second)}, overlayplan.Sources{
			Roots: roots, Latest: map[string]overlayplan.LatestResult{"a": {Handle: "a"}, "b": {Handle: "b"}},
		}).Shared)
	}
	for _, tc := range []struct {
		first, second []string
		want          int
	}{
		{[]string{"main.go"}, []string{"main.go"}, 1},
		{[]string{"@two/main.go"}, []string{"@two/main.go"}, 1},
		{[]string{"main.go"}, []string{"@two/main.go"}, 0},
		{[]string{"new", "new/a.go"}, []string{"new", "new/b.go"}, 0},
		{[]string{"new", "new/a.go"}, []string{"new", "new/a.go"}, 1},
		{[]string{"new", "new/a.go"}, []string{"new"}, 1},
	} {
		if got := overlaps(tc.first, tc.second); got != tc.want {
			t.Fatalf("%s and %s share %d paths, want %d", tc.first, tc.second, got, tc.want)
		}
	}
}
