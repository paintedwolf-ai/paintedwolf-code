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
	src.Results = map[string]overlayplan.Result{}
	for _, r := range results {
		tasks = append(tasks, api.WorkerTask{
			ID: r.id, ParentSessionID: planned, Status: api.WorkerStatusComplete, MergeStatus: r.status, WorkspaceRoot: "/branches/" + r.id,
			Scope:  &api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: r.base},
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: r.paths}},
		})
		src.Results[r.id] = overlayplan.Result{WorkerID: r.id, Handle: r.id}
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

func TestRefusedAncestryIsNotPromotable(t *testing.T) {
	refuses := func(id string) overlayplan.Sources {
		return overlayplan.Sources{Accepts: func(task api.WorkerTask) bool { return task.ID != id }}
	}
	type reasons map[string]overlayplan.Reason
	for name, tc := range map[string]struct {
		results []stacked
		src     overlayplan.Sources
		refused reasons
	}{
		"cycle": {
			results: []stacked{{id: "a", base: "c", status: pending}, {id: "b", base: "a", status: pending}, {id: "c", base: "b", status: pending}, {id: "free", status: pending}},
			refused: reasons{"a": overlayplan.ReasonCycle, "b": overlayplan.ReasonCycle, "c": overlayplan.ReasonCycle},
		},
		"absent parent": {
			results: []stacked{{id: "a", base: "missing", status: pending}, {id: "free", status: pending}},
			refused: reasons{"a": overlayplan.ReasonParent},
		},
		"rejected parent": {
			results: []stacked{{id: "base", status: api.WorkerMergeStatusRejected}, {id: "a", base: "base", status: pending}, {id: "free", status: pending}},
			refused: reasons{"a": overlayplan.ReasonParent},
		},
		"unreadable parent": {
			results: []stacked{{id: "base", status: pending}, {id: "a", base: "base", status: pending}, {id: "b", base: "a", status: pending}, {id: "free", status: pending}},
			src:     refuses("base"),
			refused: reasons{"base": overlayplan.ReasonUnreadable, "a": overlayplan.ReasonIncompatible, "b": overlayplan.ReasonIncompatible},
		},
	} {
		t.Run(name, func(t *testing.T) {
			for id, e := range plan(tc.results, tc.src) {
				refused := tc.refused[id]
				if e.Reason != refused || e.Promotable != (refused == "") || (e.Position > 0) != e.Promotable {
					t.Fatalf("%s = %+v, want reason %q", id, e, refused)
				}
				if refused != overlayplan.ReasonCycle {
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

// Over random stacks, rounds, states and previews, a result has a place or a
// reason, never both; what is placed follows what it builds on; and a base is
// always named by the result that carries it.
func TestEveryResultHasAPlaceOrAReason(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for range 2000 {
		var tasks []api.WorkerTask
		src := overlayplan.Sources{Results: map[string]overlayplan.Result{}}
		previews := map[string]overlayplan.PreviewSnapshot{}
		latest := map[string]string{}
		count := 2 + rng.IntN(7)
		pick := func() []string {
			if rng.IntN(3) > 0 {
				return nil
			}
			return []string{"r" + strconv.Itoa(rng.IntN(count))}
		}
		for i := range count {
			id, base := "r"+strconv.Itoa(i), ""
			if i > 0 && rng.IntN(2) == 0 {
				base = "r" + strconv.Itoa(rng.IntN(i))
			}
			task := api.WorkerTask{
				ID: id, ParentSessionID: planned, Status: api.WorkerStatusComplete, MergeStatus: pending,
				Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: base}, Result: &api.WorkerResult{Status: "complete"},
			}
			if rng.IntN(5) == 0 {
				task.Status = api.WorkerStatusFailed
			}
			worker := "w" + strconv.Itoa(rng.IntN(count))
			latest[worker] = id
			tasks = append(tasks, task)
			src.Results[id] = overlayplan.Result{WorkerID: worker, Handle: id, Round: int64(i), Shelved: rng.IntN(5) == 0}
			previews[id] = overlayplan.PreviewSnapshot{Current: true, PromoteAfter: pick(), BlockedBy: pick()}
		}
		src.Preview = func(id string) (overlayplan.PreviewSnapshot, bool) { return previews[id], true }
		built := overlayplan.Build(planned, tasks, src)
		if len(built.Entries) != count {
			t.Fatalf("%d of %d results are planned", len(built.Entries), count)
		}
		entries := map[string]overlayplan.Entry{}
		for _, e := range built.Entries {
			entries[e.Handle] = e
		}
		for _, task := range tasks {
			e := entries[task.ID]
			if (e.Position > 0) != (e.Reason == "") || e.Position > 0 && len(e.BlockedBy) > 0 {
				t.Fatalf("%s has a place and a reason: %+v", task.ID, e)
			}
			if task.Scope.BaseOverlayID == "" {
				continue
			}
			carrier := latest[src.Results[task.Scope.BaseOverlayID].WorkerID]
			if carrier == task.ID {
				continue
			}
			if !slices.Contains(e.After, carrier) {
				t.Fatalf("%s builds on %s and lands after %v", task.ID, carrier, e.After)
			}
			switch base := entries[carrier]; {
			case e.Reason == overlayplan.ReasonBaseNotPlaced && !slices.ContainsFunc(e.BlockedBy, func(id string) bool { return entries[id].Position == 0 }):
				t.Fatalf("%s waits on a base it does not name: %+v", task.ID, e)
			case e.Position > 0 && base.Position == 0:
				t.Fatalf("%s is placed and its base is not: %+v", task.ID, base)
			case e.Position > 0 && base.Position > e.Position && !reaches(tasks, src.Results, latest, carrier, task.ID):
				t.Fatalf("%s is placed before its base %s", task.ID, carrier)
			}
		}
	}
}

// reaches reports that one result builds on another once each base stands for
// the result that carries it: rounds of two workers can build on each other.
func reaches(tasks []api.WorkerTask, results map[string]overlayplan.Result, latest map[string]string, from, to string) bool {
	base := map[string]string{}
	for _, task := range tasks {
		base[task.ID] = task.Scope.BaseOverlayID
	}
	seen := map[string]bool{}
	for queue := []string{from}; len(queue) > 0; queue = queue[1:] {
		if queue[0] == to {
			return true
		}
		if seen[queue[0]] {
			continue
		}
		seen[queue[0]] = true
		for at := base[queue[0]]; at != ""; at = base[at] {
			queue = append(queue, latest[results[at].WorkerID])
		}
	}
	return false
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
			Roots: roots, Results: map[string]overlayplan.Result{"a": {WorkerID: "a", Handle: "a"}, "b": {WorkerID: "b", Handle: "b"}},
		}).Shared)
	}
	for _, tc := range []struct {
		first, second []string
		want          int
	}{
		{[]string{"main.go"}, []string{"main.go"}, 1},
		{[]string{"@two/main.go"}, []string{"@two/main.go"}, 1},
		{[]string{"main.go"}, []string{"@two/main.go"}, 0},
	} {
		if got := overlaps(tc.first, tc.second); got != tc.want {
			t.Fatalf("%s and %s share %d paths, want %d", tc.first, tc.second, got, tc.want)
		}
	}
}
