package overlayplan_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestUnfinishedLegsStillShowSharedFiles(t *testing.T) {
	tasks := []api.WorkerTask{
		{
			ID: "job-partial", ParentSessionID: "sess-1", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{
				Status:           "partial",
				CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
				ChangeReport:     &api.WorkerChangeReport{ChangedPaths: []string{"status.py"}},
			},
			WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/tmp/o-partial"},
		},
		{
			ID: "job-blocked", ParentSessionID: "sess-1", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{
				Status:       "blocked",
				ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"status.py"}},
			},
			WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/tmp/o-blocked"},
		},
	}
	plan := overlayplan.Build([]overlayplan.LatestResult{{Worker: "a", Handle: "r-a", Jobs: tasks[:1]}, {Worker: "b", Handle: "r-b", Jobs: tasks[1:]}})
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
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: paths}}, WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/tmp/" + id}}
	}
	plan := overlayplan.Build([]overlayplan.LatestResult{
		{Worker: "fixer", Handle: "r-fixer", Jobs: []api.WorkerTask{pending("fixer-2", "new.go"), pending("fixer-1", "total.go")}},
		{Worker: "docs", Handle: "r-docs", Jobs: []api.WorkerTask{pending("docs-1", "total.go")}},
	})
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
