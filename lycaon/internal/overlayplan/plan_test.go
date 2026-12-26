package overlayplan_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOverlayPlansOnlyIncludeRecognizedLiveJobs(t *testing.T) {
	t.Parallel()
	var eligible, excluded []api.WorkerTask
	latest := make(map[string]overlayplan.LatestResult)
	expected := make(map[string]string)
	for _, status := range append(api.AllWorkerMergeStatusValues(), "", "future") {
		id := "job-" + string(status)
		task := api.WorkerTask{ID: id, ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: status}
		latest[id] = overlayplan.LatestResult{Worker: id, Handle: "result-" + id}
		if slices.Contains(api.WorkerMergeStatusInFlightValues(), status) {
			eligible = append(eligible, task)
			expected[id] = latest[id].Handle
			task.Status = api.WorkerStatusRunning
			task.ID += "-active"
			latest[task.ID] = overlayplan.LatestResult{Handle: "result-" + task.ID}
		}
		excluded = append(excluded, task)
	}
	if len(eligible) == 0 {
		t.Fatal("no recognized live merge phases")
	}
	empty := overlayplan.Build("s", excluded, latest)
	if empty.PendingCount != 0 || len(empty.Entries) != 0 {
		t.Fatalf("excluded tasks entered the plan: %+v", empty)
	}
	plan := overlayplan.Build("s", append(excluded, eligible...), latest)
	if plan.PendingCount != len(eligible) || len(plan.Entries) != len(eligible) {
		t.Fatalf("mixed plan: %+v", plan)
	}
	for _, entry := range plan.Entries {
		if entry.OverlayID != expected[entry.Worker] {
			t.Fatalf("wrong pending result %+v", entry)
		}
	}
}
func TestUnfinishedLegsStillShowSharedFiles(t *testing.T) {
	tasks := []api.WorkerTask{
		{
			ID: "job-partial", ParentSessionID: "sess-1", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{
				Status:           "partial",
				CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
				ChangeReport:     &api.WorkerChangeReport{ChangedPaths: []string{"status.py"}},
			},
			WorkspaceRoot: "/tmp/o-partial",
		},
		{
			ID: "job-blocked", ParentSessionID: "sess-1", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{
				Status:       "blocked",
				ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"status.py"}},
			},
			WorkspaceRoot: "/tmp/o-blocked",
		},
	}
	plan := overlayplan.Build("sess-1", tasks, map[string]overlayplan.LatestResult{"job-partial": {Worker: "a", Handle: "r-a"}, "job-blocked": {Worker: "b", Handle: "r-b"}})
	if plan.PendingCount != 2 {
		t.Fatalf("pending_count = %d, want 2", plan.PendingCount)
	}
	if len(plan.SharedPaths) != 1 || !slices.Equal(plan.SharedPaths[0].OverlayIDs, []string{"r-a", "r-b"}) {
		t.Fatalf("shared paths %+v", plan.SharedPaths)
	}
}
func TestMergePlanCoversEachWorkersLatestResult(t *testing.T) {
	pending := func(id string, paths ...string) api.WorkerTask {
		return api.WorkerTask{ID: id, ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: paths}}, WorkspaceRoot: "/tmp/" + id}
	}
	tasks := []api.WorkerTask{pending("fixer-1", "total.go"), pending("fixer-2", "total.go"), pending("docs-1", "total.go")}
	plan := overlayplan.Build("s", tasks, map[string]overlayplan.LatestResult{"fixer-2": {Worker: "fixer", Handle: "r-fixer"}, "docs-1": {Worker: "docs", Handle: "r-docs"}})
	if plan.PendingCount != 2 || len(plan.Entries) != 2 {
		t.Fatalf("plan = %+v", plan)
	}
	for _, e := range plan.Entries {
		if (e.Worker == "fixer") != (e.OverlayID == "r-fixer") {
			t.Fatalf("entry = %+v", e)
		}

	}
	if len(plan.SharedPaths) != 1 || len(plan.SharedPaths[0].OverlayIDs) != 2 {
		t.Fatalf("shared = %+v", plan.SharedPaths)
	}
}
