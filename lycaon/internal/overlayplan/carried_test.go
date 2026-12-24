package overlayplan_test

import (
	"errors"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/pkg/api"
)

const planned = "sess-1"

type stacked struct {
	id, base string
	status   api.WorkerMergeStatus
	paths    []string
}

func checkpointOf(jobID string) string { return "cp-" + jobID }

// recorded is the lineage of results that each record the one they started on.
func recorded(results []stacked, unreadable ...string) *resultlineage.Lineage {
	parents := map[string][]string{}
	var read []resultlineage.Result
	for _, r := range results {
		read = append(read, resultlineage.Result{JobID: r.id, WorkerID: r.id, CheckpointID: checkpointOf(r.id), Status: r.status})
		if r.base != "" {
			parents[checkpointOf(r.id)] = []string{checkpointOf(r.base)}
		}
	}
	return resultlineage.New(read, func(id string) (resultlineage.Checkpoint, error) {
		for _, lost := range unreadable {
			if id == checkpointOf(lost) {
				return resultlineage.Checkpoint{}, errors.New("unreadable")
			}
		}
		return resultlineage.Checkpoint{Parents: parents[id]}, nil
	})
}

func plan(results []stacked, src overlayplan.Sources) map[string]overlayplan.Entry {
	var tasks []api.WorkerTask
	src.Results = map[string]overlayplan.Result{}
	if src.Lineage == nil {
		src.Lineage = recorded(results)
	}
	for _, r := range results {
		tasks = append(tasks, api.WorkerTask{
			ID: r.id, ParentSessionID: planned, Status: api.WorkerStatusComplete, MergeStatus: r.status, WorkspaceRoot: "/branches/" + r.id,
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

// The plan refuses a result for exactly what stops its landing, and what stops
// one result says nothing of another.
func TestWhatAResultCarriesDecidesWhetherItCanLand(t *testing.T) {
	const rejected, applying = api.WorkerMergeStatusRejected, api.WorkerMergeStatusApplying
	free := stacked{id: "free", status: pending}
	for name, tc := range map[string]struct {
		results    []stacked
		unreadable []string
		refused    map[string]overlayplan.Reason
		blockedBy  map[string][]string
	}{
		"rejected base": {
			results: []stacked{{id: "base", status: rejected}, {id: "a", base: "base", status: pending}, {id: "b", base: "a", status: pending}, free},
			refused: map[string]overlayplan.Reason{"a": overlayplan.ReasonBaseRejected, "b": overlayplan.ReasonBaseRejected},
		},
		"rejected below a landed base": {
			results: []stacked{{id: "old", status: rejected}, {id: "base", base: "old", status: merged}, {id: "a", base: "base", status: pending}, free},
		},
		"unrecorded base": {
			results: []stacked{{id: "a", base: "missing", status: pending}, free},
			refused: map[string]overlayplan.Reason{"a": overlayplan.ReasonBaseUnrecorded},
		},
		"unreadable base": {
			results:    []stacked{{id: "base", status: pending}, {id: "a", base: "base", status: pending}, {id: "b", base: "a", status: pending}, free},
			unreadable: []string{"base"},
			refused: map[string]overlayplan.Reason{
				"base": overlayplan.ReasonUnreadable, "a": overlayplan.ReasonUnreadable, "b": overlayplan.ReasonUnreadable,
			},
		},
		"a landing that shares changes": {
			results: []stacked{{id: "base", status: pending}, {id: "a", base: "base", status: applying}, {id: "b", base: "base", status: pending}, {id: "c", base: "a", status: pending}, free},
			refused: map[string]overlayplan.Reason{
				"base": overlayplan.ReasonBaseLanding, "a": overlayplan.ReasonApplying, "b": overlayplan.ReasonBaseLanding, "c": overlayplan.ReasonBaseLanding,
			},
			blockedBy: map[string][]string{"base": {"a"}, "b": {"a"}, "c": {"a"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := plan(tc.results, overlayplan.Sources{Lineage: recorded(tc.results, tc.unreadable...)})
			if got["free"].Handle == "" {
				t.Fatal("the unrelated result is not planned")
			}
			for id, e := range got {
				refused := tc.refused[id]
				if e.Reason != refused || e.Promotable != (refused == "") || (e.Position > 0) != e.Promotable || !slices.Equal(e.BlockedBy, tc.blockedBy[id]) {
					t.Errorf("%s = %+v, want reason %q and blocked by %v", id, e, refused, tc.blockedBy[id])
				}
			}
		})
	}
}

// Over random rounds, stacks, states and previews, a result has a place or a
// reason, never both; what is placed follows what it carries; and what it
// carries is always named by the result that is to land it.
func TestEveryResultHasAPlaceOrAReason(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for range 2000 {
		var tasks []api.WorkerTask
		var history []stacked
		src := overlayplan.Sources{Results: map[string]overlayplan.Result{}}
		previews := map[string]overlayplan.PreviewSnapshot{}
		latest, builtOn := map[string]string{}, map[string]string{}
		count := 2 + rng.IntN(7)
		pick := func() []string {
			if rng.IntN(3) > 0 {
				return nil
			}
			return []string{"r" + strconv.Itoa(rng.IntN(count))}
		}
		for i := range count {
			id, worker := "r"+strconv.Itoa(i), "w"+strconv.Itoa(rng.IntN(count))
			// A worker's next round goes on from its last; a first one may start on any.
			base := latest[worker]
			if base == "" && i > 0 && rng.IntN(2) == 0 {
				base = "r" + strconv.Itoa(rng.IntN(i))
			}
			latest[worker], builtOn[id] = id, base
			history = append(history, stacked{id: id, base: base, status: pending})
			task := api.WorkerTask{ID: id, ParentSessionID: planned, Status: api.WorkerStatusComplete, MergeStatus: pending, Result: &api.WorkerResult{Status: "complete"}}
			if rng.IntN(5) == 0 {
				task.Status = api.WorkerStatusFailed
			}
			tasks = append(tasks, task)
			src.Results[id] = overlayplan.Result{WorkerID: worker, Handle: id, Round: int64(i), Shelved: rng.IntN(5) == 0}
			previews[id] = overlayplan.PreviewSnapshot{Current: true, PromoteAfter: pick(), BlockedBy: pick()}
		}
		src.Lineage = recorded(history)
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
			if superseded := latest[src.Results[task.ID].WorkerID] != task.ID; superseded != (e.Reason == overlayplan.ReasonSuperseded) {
				t.Fatalf("%s has a later round = %v and reads %+v", task.ID, superseded, e)
			}
			for base := builtOn[task.ID]; base != ""; base = builtOn[base] {
				carrier := latest[src.Results[base].WorkerID]
				if carrier == latest[src.Results[task.ID].WorkerID] {
					continue
				}
				if !slices.Contains(e.After, carrier) {
					t.Fatalf("%s carries %s and lands after %v", task.ID, base, e.After)
				}
				switch at := entries[carrier]; {
				case e.Reason == overlayplan.ReasonBaseNotPlaced && !slices.ContainsFunc(e.BlockedBy, func(id string) bool { return entries[id].Position == 0 }):
					t.Fatalf("%s waits on a base it does not name: %+v", task.ID, e)
				case e.Position > 0 && at.Position == 0:
					t.Fatalf("%s is placed and its base is not: %+v", task.ID, at)
				case e.Position > 0 && at.Position > e.Position:
					t.Fatalf("%s is placed before its base %s", task.ID, carrier)
				}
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
