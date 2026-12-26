package overlayplan_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBuildOverlayMergePlanRetainsDisjointResultBesideCycle(t *testing.T) {
	tasks := []api.WorkerTask{
		{ID: "job-themes", ParentSessionID: "sess-1", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Scope:  &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"suggested.py"}},
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"themes.py"}}}, WorkspaceRoot: "/tmp/o1"},
		{ID: "job-timing", ParentSessionID: "sess-1", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"prompt.py"}}}, WorkspaceRoot: "/tmp/o2"},
		{ID: "job-history", ParentSessionID: "sess-1", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"history.py"}}}, WorkspaceRoot: "/tmp/o3"},
		{ID: "job-alias", ParentSessionID: "sess-1", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"prompt.py", "history.py", "aliases.py"}}}, WorkspaceRoot: "/tmp/o4"},
	}
	preview := func(_ string, jobID string) (overlayplan.PreviewSnapshot, bool) {
		switch jobID {
		case "job-timing":
			return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanIfFirst, BlockedBy: []string{"job-alias"}}, true
		case "job-history":
			return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanIfFirst, BlockedBy: []string{"job-alias"}}, true
		case "job-alias":
			return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanIfFirst, BlockedBy: []string{"job-timing", "job-history"}}, true
		default:
			return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderIndependent}, true
		}
	}
	latest := map[string]overlayplan.LatestResult{
		"job-themes": {Worker: "themes", Handle: "r-themes"}, "job-timing": {Worker: "timing", Handle: "r-timing"},
		"job-history": {Worker: "history", Handle: "r-history"}, "job-alias": {Worker: "alias", Handle: "r-alias"},
	}
	plan := overlayplan.Build("sess-1", tasks, preview, latest)
	if plan.PendingCount != 4 {
		t.Fatalf("pending_count=%d", plan.PendingCount)
	}
	if len(plan.SharedPaths) != 2 {
		t.Fatalf("shared_paths=%v", plan.SharedPaths)
	}
	if !slices.Equal(plan.PromoteSequence, []string{"r-themes"}) {
		t.Fatalf("sequence includes a cycle: %v", plan.PromoteSequence)
	}
}

func TestSequenceRequiresProofForSharedResults(t *testing.T) {
	for _, tc := range []struct {
		name string
		a, b overlayplan.PreviewSnapshot
		want []string
	}{
		{"independent", overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderIndependent, OverlapJobIDs: []string{"b"}}, overlayplan.PreviewSnapshot{}, []string{"r-a", "r-b", "r-c"}},
		{"earlier_independence", overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderIndependent, OverlapJobIDs: []string{"earlier"}}, overlayplan.PreviewSnapshot{}, []string{"r-c"}},
		{"stale", overlayplan.PreviewSnapshot{}, overlayplan.PreviewSnapshot{}, []string{"r-c"}},
		{"sequential", overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderSequential}, overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanIfFirst, BlockedBy: []string{"a"}}, []string{"r-c"}},
		{"one_direction", overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanAfter, PromoteAfter: []string{"b"}}, overlayplan.PreviewSnapshot{}, []string{"r-b", "r-a", "r-c"}},
		{"missing_direction", overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanAfter}, overlayplan.PreviewSnapshot{}, []string{"r-c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tasks []api.WorkerTask
			latest := map[string]overlayplan.LatestResult{}
			for _, id := range []string{"a", "b", "c"} {
				path := "shared"
				if id == "c" {
					path = "separate"
				}
				tasks = append(tasks, api.WorkerTask{ID: id, ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending, TouchedPaths: []string{path}})
				latest[id] = overlayplan.LatestResult{Handle: "r-" + id}
			}
			plan := overlayplan.Build("s", tasks, func(_, id string) (overlayplan.PreviewSnapshot, bool) {
				snap := map[string]overlayplan.PreviewSnapshot{"a": tc.a, "b": tc.b}[id]
				return snap, snap.PromoteOrder != ""
			}, latest)
			if len(plan.SharedPaths) != 1 || !slices.Equal(plan.SharedPaths[0].OverlayIDs, []string{"r-a", "r-b"}) || !slices.Equal(plan.PromoteSequence, tc.want) {
				t.Fatalf("plan %+v, want sequence %v", plan, tc.want)
			}
		})
	}
}

func TestOverlayPlansOnlyPreviewRecognizedLiveJobs(t *testing.T) {
	t.Parallel()
	var eligible, excluded []api.WorkerTask
	latest := make(map[string]overlayplan.LatestResult)
	expected := make(map[string]string)
	for _, status := range append(api.AllWorkerMergeStatusValues(), "", "future") {
		id := "job-" + string(status)
		task := api.WorkerTask{ID: id, ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: status}
		latest[id] = overlayplan.LatestResult{Handle: "result-" + id}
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
	previewed := make(map[string]bool)
	preview := func(session, id string) (overlayplan.PreviewSnapshot, bool) {
		if session != "s" || expected[id] == "" || previewed[id] {
			t.Fatalf("unexpected preview for %q/%q", session, id)
		}
		previewed[id] = true
		return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderIndependent}, true
	}
	empty := overlayplan.Build("s", excluded, preview, latest)
	if empty.PendingCount != 0 || len(empty.Entries) != 0 || len(empty.PromoteSequence) != 0 || len(previewed) != 0 {
		t.Fatalf("excluded tasks entered the plan: %+v", empty)
	}
	plan := overlayplan.Build("s", append(excluded, eligible...), preview, latest)
	if plan.PendingCount != len(eligible) || len(plan.Entries) != len(eligible) || len(plan.PromoteSequence) != len(eligible) {
		t.Fatalf("mixed plan: %+v", plan)
	}
	for id, handle := range expected {
		if !previewed[id] || !slices.Contains(plan.PromoteSequence, handle) {
			t.Errorf("missing preview or promotion of %q", id)
		}
	}
}

func TestPromotionRequiresEachSuppliedWorkerGradeToAgree(t *testing.T) {
	t.Parallel()
	task := api.WorkerTask{ID: "job", ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending}
	check := func(want bool) {
		t.Helper()
		plan := overlayplan.Build("s", []api.WorkerTask{task}, func(string, string) (overlayplan.PreviewSnapshot, bool) {
			return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderIndependent}, true
		}, map[string]overlayplan.LatestResult{"job": {Handle: "result"}})
		if plan.PendingCount != 1 || len(plan.Entries) != 1 || plan.Entries[0].OverlayID != "result" {
			t.Fatalf("unresolved overlay disappeared: %+v", plan)
		}
		if (want && !slices.Equal(plan.PromoteSequence, []string{"result"})) || (!want && len(plan.PromoteSequence) != 0) {
			t.Fatalf("leg %q and result %+v: promote %v, want %v", api.WorkerTaskLegStatus(task), task.Result, plan.PromoteSequence, want)
		}
	}
	check(true)
	summaries, grades := api.AllWorkerSummaryStatusValues(), api.AllCompletionLegStatusValues()
	if !slices.Contains(summaries, api.WorkerSummaryStatusComplete) || !slices.Contains(summaries, api.WorkerSummaryStatusFailed) ||
		!slices.Contains(grades, api.CompletionLegStatusComplete) || len(grades) < 2 {
		t.Fatal("missing successful or unfinished worker outcomes")
	}
	for _, status := range append(summaries, "", "future") {
		task.Result = &api.WorkerResult{Status: string(status)}
		ok := status == "" || status == api.WorkerSummaryStatusComplete || status == api.WorkerSummaryStatusOpen
		check(ok)
		for _, grade := range append(grades, "", "future") {
			task.Result.CompletionReport = &api.WorkerCompletionReport{LegStatus: grade}
			check(ok && grade == api.CompletionLegStatusComplete)
		}
	}
}

func TestBuildOverlayMergePlanExcludesUnfinishedLegsFromPromoteSequence(t *testing.T) {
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
	plan := overlayplan.Build("sess-1", tasks, func(string, string) (overlayplan.PreviewSnapshot, bool) {
		return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderIndependent}, true
	}, map[string]overlayplan.LatestResult{"job-partial": {Worker: "a", Handle: "r-a"}, "job-blocked": {Worker: "b", Handle: "r-b"}})
	if plan.PendingCount != 2 {
		t.Fatalf("pending_count = %d, want 2", plan.PendingCount)
	}
	if len(plan.PromoteSequence) != 0 {
		t.Fatalf("promote_sequence = %v, want empty for unfinished legs", plan.PromoteSequence)
	}
	if len(plan.SharedPaths) != 1 || plan.SharedPaths[0].Path != "status.py" {
		t.Fatalf("shared_paths = %v, want status.py", plan.SharedPaths)
	}
}

// A worker's earlier round takes no place of its own: landing its latest
// result disposes it. Every reference is a result handle and a worker name.
func TestMergePlanCoversEachWorkersLatestResult(t *testing.T) {
	pending := func(id string, paths ...string) api.WorkerTask {
		return api.WorkerTask{ID: id, ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: paths}}, WorkspaceRoot: "/tmp/" + id}
	}
	tasks := []api.WorkerTask{pending("fixer-1", "total.go"), pending("fixer-2", "total.go"), pending("docs-1", "total.go")}
	plan := overlayplan.Build("s", tasks, func(_, jobID string) (overlayplan.PreviewSnapshot, bool) {
		if jobID == "fixer-2" {
			return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanAfter, PromoteAfter: []string{"docs-1", "fixer-1"}}, true
		}
		return overlayplan.PreviewSnapshot{}, false
	}, map[string]overlayplan.LatestResult{"fixer-2": {Worker: "fixer", Handle: "r-fixer"}, "docs-1": {Worker: "docs", Handle: "r-docs"}})
	if plan.PendingCount != 2 || len(plan.Entries) != 2 {
		t.Fatalf("plan = %+v", plan)
	}
	for _, e := range plan.Entries {
		if (e.Worker == "fixer") != (e.OverlayID == "r-fixer") {
			t.Fatalf("entry = %+v", e)
		}
		if e.Worker == "fixer" && (len(e.PromoteAfter) != 1 || e.PromoteAfter[0] != "r-docs") {
			t.Fatalf("promote_after = %v", e.PromoteAfter)
		}
	}
	if len(plan.SharedPaths) != 1 || len(plan.SharedPaths[0].OverlayIDs) != 2 {
		t.Fatalf("shared = %+v", plan.SharedPaths)
	}
	if len(plan.PromoteSequence) != 2 || plan.PromoteSequence[0] != "r-docs" || plan.PromoteSequence[1] != "r-fixer" {
		t.Fatalf("sequence = %v", plan.PromoteSequence)
	}
}

func TestMergePlanDoesNotOrderUnknownOverlaps(t *testing.T) {
	task := api.WorkerTask{ID: "job", ParentSessionID: "parent", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending}
	plan := overlayplan.Build("parent", []api.WorkerTask{task}, func(string, string) (overlayplan.PreviewSnapshot, bool) {
		return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderUnknown, UnknownOverlap: &api.WorkerUnknownOverlap{Workers: []string{"editor"}}}, true
	}, map[string]overlayplan.LatestResult{"job": {Worker: "builder", Handle: "r1"}})
	if len(plan.PromoteSequence) != 0 || len(plan.Entries) != 1 || plan.Entries[0].UnknownOverlap == nil || !slices.Equal(plan.Entries[0].UnknownOverlap.Workers, []string{"editor"}) {
		t.Fatalf("plan %+v", plan)
	}
}

func TestSequenceWithholdsAWholeCycle(t *testing.T) {
	tasks := []api.WorkerTask{}
	latest := map[string]overlayplan.LatestResult{}
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		tasks = append(tasks, api.WorkerTask{ID: id, ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending, TouchedPaths: []string{id}})
		latest[id] = overlayplan.LatestResult{Handle: id}
	}
	edges := map[string]string{"a": "b", "b": "c", "c": "a", "d": "b"}
	plan := overlayplan.Build("s", tasks, func(_, id string) (overlayplan.PreviewSnapshot, bool) {
		to, ok := edges[id]
		return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanIfFirst, BlockedBy: []string{to}}, ok
	}, latest)
	if !slices.Equal(plan.PromoteSequence, []string{"e"}) {
		t.Fatalf("cycle left %v", plan.PromoteSequence)
	}
}
