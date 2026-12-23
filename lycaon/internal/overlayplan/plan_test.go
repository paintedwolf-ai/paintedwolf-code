package overlayplan_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBuildOverlayMergePlanPromoteSequenceFromBlockedBy(t *testing.T) {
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
	preview := func(jobID string) (overlayplan.PreviewSnapshot, bool) {
		switch jobID {
		case "job-timing":
			return overlayplan.PreviewSnapshot{Current: true, PromoteOrder: api.WorkerPromoteOrderCleanIfFirst, BlockedBy: []string{"job-alias"}}, true
		case "job-history":
			return overlayplan.PreviewSnapshot{Current: true, PromoteOrder: api.WorkerPromoteOrderCleanIfFirst, BlockedBy: []string{"job-alias"}}, true
		case "job-alias":
			return overlayplan.PreviewSnapshot{Current: true, PromoteOrder: api.WorkerPromoteOrderCleanIfFirst, BlockedBy: []string{"job-timing", "job-history"}}, true
		default:
			return overlayplan.PreviewSnapshot{Current: true, PromoteOrder: api.WorkerPromoteOrderIndependent}, true
		}
	}
	results := map[string]overlayplan.Result{
		"job-themes": {WorkerID: "themes", Worker: "themes", Handle: "r-themes"}, "job-timing": {WorkerID: "timing", Worker: "timing", Handle: "r-timing"},
		"job-history": {WorkerID: "history", Worker: "history", Handle: "r-history"}, "job-alias": {WorkerID: "alias", Worker: "alias", Handle: "r-alias"},
	}
	plan := overlayplan.Build("sess-1", tasks, overlayplan.Sources{Preview: preview, Results: results}).Wire()
	if plan.PendingCount != 4 {
		t.Fatalf("pending_count=%d", plan.PendingCount)
	}
	if len(plan.SharedPaths) != 2 {
		t.Fatalf("shared_paths=%v", plan.SharedPaths)
	}
	seq := plan.PromoteSequence
	if len(seq) != 4 {
		t.Fatalf("sequence=%v", seq)
	}
	if seq[0] != "r-themes" {
		t.Fatalf("themes should promote first: %v", seq)
	}
	if seq[len(seq)-1] != "r-alias" {
		t.Fatalf("alias should promote last: %v", seq)
	}
}

// Only a result still on its way to landing is previewed or listed, and only
// one the promotion would accept is suggested.
func TestOverlayPlansOnlyPreviewRecognizedLiveJobs(t *testing.T) {
	t.Parallel()
	var tasks []api.WorkerTask
	results := map[string]overlayplan.Result{}
	var live, listed, suggested []string
	for _, status := range append(api.AllWorkerMergeStatusValues(), "", "future") {
		for _, job := range []api.WorkerStatus{api.WorkerStatusComplete, api.WorkerStatusRunning} {
			id := string(status) + "/" + string(job)
			tasks = append(tasks, api.WorkerTask{ID: id, ParentSessionID: "s", Status: job, MergeStatus: status})
			results[id] = overlayplan.Result{WorkerID: id, Handle: id}
			if !slices.Contains(api.WorkerMergeStatusInFlightValues(), status) {
				continue
			}
			live = append(live, id)
			if job == api.WorkerStatusComplete {
				listed = append(listed, id)
				if status == api.WorkerMergeStatusPending {
					suggested = append(suggested, id)
				}
			}
		}
	}
	var previewed []string
	plan := overlayplan.Build("s", tasks, overlayplan.Sources{Results: results, Preview: func(id string) (overlayplan.PreviewSnapshot, bool) {
		previewed = append(previewed, id)
		return overlayplan.PreviewSnapshot{Current: true, PromoteOrder: api.WorkerPromoteOrderIndependent}, true
	}})
	wire := plan.Wire()
	var shown []string
	for _, e := range wire.Entries {
		shown = append(shown, e.OverlayID)
	}
	for name, got := range map[string][2][]string{"previewed": {previewed, live}, "listed": {shown, listed}, "suggested": {wire.PromoteSequence, suggested}} {
		slices.Sort(got[0])
		slices.Sort(got[1])
		if len(got[1]) == 0 || !slices.Equal(got[0], got[1]) {
			t.Fatalf("%s %v, want %v", name, got[0], got[1])
		}
	}
}

func TestPromotionRequiresEachSuppliedWorkerGradeToAgree(t *testing.T) {
	t.Parallel()
	task := api.WorkerTask{ID: "job", ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending}
	check := func(want bool) {
		t.Helper()
		plan := overlayplan.Build("s", []api.WorkerTask{task}, overlayplan.Sources{
			Results: map[string]overlayplan.Result{"job": {Handle: "result"}},
		}).Wire()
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
	plan := overlayplan.Build("sess-1", tasks, overlayplan.Sources{
		Preview: func(string) (overlayplan.PreviewSnapshot, bool) {
			return overlayplan.PreviewSnapshot{Current: true, PromoteOrder: api.WorkerPromoteOrderIndependent}, true
		},
		Results: map[string]overlayplan.Result{"job-partial": {WorkerID: "a", Worker: "a", Handle: "r-a"}, "job-blocked": {WorkerID: "b", Worker: "b", Handle: "r-b"}},
	}).Wire()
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
	plan := overlayplan.Build("s", tasks, overlayplan.Sources{
		Preview: func(jobID string) (overlayplan.PreviewSnapshot, bool) {
			if jobID == "fixer-2" {
				return overlayplan.PreviewSnapshot{Current: true, PromoteOrder: api.WorkerPromoteOrderCleanAfter, PromoteAfter: []string{"docs-1", "fixer-1"}}, true
			}
			return overlayplan.PreviewSnapshot{}, false
		},
		Lineage: recorded([]stacked{{id: "fixer-1", status: api.WorkerMergeStatusPending}, {id: "fixer-2", base: "fixer-1", status: api.WorkerMergeStatusPending}, {id: "docs-1", status: api.WorkerMergeStatusPending}}),
		Results: map[string]overlayplan.Result{"fixer-1": {WorkerID: "fixer", Worker: "fixer", Handle: "r-fixer-1", Round: 1}, "fixer-2": {WorkerID: "fixer", Worker: "fixer", Handle: "r-fixer", Round: 2}, "docs-1": {WorkerID: "docs", Worker: "docs", Handle: "r-docs"}},
	}).Wire()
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
