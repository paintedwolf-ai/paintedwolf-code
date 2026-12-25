package overlayplan_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/pkg/api"
)

// judgedBy asks one function how each task merges.
func judgedBy(tasks []api.WorkerTask, judge func(task api.WorkerTask) (overlayplan.Judgement, error)) map[string]overlayplan.Judged {
	out := map[string]overlayplan.Judged{}
	for _, task := range tasks {
		judgement, err := judge(task)
		out[task.ID] = overlayplan.Judged{Judgement: judgement, Err: err}
	}
	return out
}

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
	judge := func(task api.WorkerTask) (overlayplan.Judgement, error) {
		switch task.ID {
		case "job-timing", "job-history":
			return overlayplan.Judgement{Order: api.WorkerPromoteOrderCleanIfFirst, Before: []string{"job-alias"}}, nil
		case "job-alias":
			return overlayplan.Judgement{Order: api.WorkerPromoteOrderCleanIfFirst, Before: []string{"job-timing", "job-history"}}, nil
		default:
			return overlayplan.Judgement{Order: api.WorkerPromoteOrderIndependent}, nil
		}
	}
	results := map[string]overlayplan.Result{
		"job-themes": {WorkerID: "themes", Worker: "themes", Handle: "r-themes"}, "job-timing": {WorkerID: "timing", Worker: "timing", Handle: "r-timing"},
		"job-history": {WorkerID: "history", Worker: "history", Handle: "r-history"}, "job-alias": {WorkerID: "alias", Worker: "alias", Handle: "r-alias"},
	}
	plan := overlayplan.Build("sess-1", tasks, overlayplan.Sources{Merges: true, Judged: judgedBy(tasks, judge), Results: results}).Wire()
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

// Only a result still on its way to landing is listed, and only one that a landing
// would accept is judged. An unfinished one may still land but is not suggested.
func TestOverlayPlansOnlyJudgeWhatCanLand(t *testing.T) {
	t.Parallel()
	var tasks []api.WorkerTask
	results := map[string]overlayplan.Result{}
	var admitted, listed, suggested []string
	for _, status := range append(api.AllWorkerMergeStatusValues(), "", "future") {
		for _, job := range []api.WorkerStatus{api.WorkerStatusComplete, api.WorkerStatusRunning} {
			id := string(status) + "/" + string(job)
			tasks = append(tasks, api.WorkerTask{ID: id, ParentSessionID: "s", Status: job, MergeStatus: status})
			results[id] = overlayplan.Result{WorkerID: id, Handle: id}
			if !slices.Contains(api.WorkerMergeStatusInFlightValues(), status) {
				continue
			}
			if status == api.WorkerMergeStatusPending {
				admitted = append(admitted, id)
			}
			if job == api.WorkerStatusComplete {
				listed = append(listed, id)
				if status == api.WorkerMergeStatusPending {
					suggested = append(suggested, id)
				}
			}
		}
	}
	plan := overlayplan.Build("s", tasks, overlayplan.Sources{Results: results})
	wire := plan.Wire()
	var shown []string
	for _, e := range wire.Entries {
		shown = append(shown, e.OverlayID)
	}
	for name, got := range map[string][2][]string{"admitted": {plan.Admitted(), admitted}, "listed": {shown, listed}, "suggested": {wire.PromoteSequence, suggested}} {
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
		Merges: true, Judged: judgedBy(tasks, func(api.WorkerTask) (overlayplan.Judgement, error) {
			return overlayplan.Judgement{Order: api.WorkerPromoteOrderIndependent}, nil
		}),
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
		Merges: true, Judged: judgedBy(tasks, func(task api.WorkerTask) (overlayplan.Judgement, error) {
			if task.ID == "fixer-2" {
				return overlayplan.Judgement{Order: api.WorkerPromoteOrderCleanAfter, After: []string{"docs-1", "fixer-1"}}, nil
			}
			return overlayplan.Judgement{}, nil
		}),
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

// Until the results were judged, a plan says neither that one is clean nor in which
// order they land. One that could not be judged says so and keeps its place.
func TestAPlanSaysWhatIsNotKnownOfAMerge(t *testing.T) {
	unreadable := errors.New("unreadable")
	var tasks []api.WorkerTask
	results := map[string]overlayplan.Result{}
	for _, id := range []string{"a", "b"} {
		tasks = append(tasks, api.WorkerTask{ID: id, ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending})
		results[id] = overlayplan.Result{WorkerID: id, Handle: id}
	}
	pending := overlayplan.Build("s", tasks, overlayplan.Sources{Results: results, Merges: true}).Wire()
	if len(pending.Entries) != 2 || len(pending.PromoteSequence) != 0 {
		t.Fatalf("before a look the plan is %+v", pending)
	}
	for _, e := range pending.Entries {
		if e.Merge != api.WorkerMergeOutlookPending || e.PromoteOrder != "" || len(e.CleanPaths) != 0 {
			t.Errorf("before a look %s reads %+v", e.OverlayID, e)
		}
	}
	plan := overlayplan.Build("s", tasks, overlayplan.Sources{
		Results: results, Merges: true,
		Judged: judgedBy(tasks, func(task api.WorkerTask) (overlayplan.Judgement, error) {
			if task.ID == "b" {
				return overlayplan.Judgement{}, unreadable
			}
			return overlayplan.Judgement{Order: api.WorkerPromoteOrderIndependent}, nil
		}),
	})
	outlook := map[string]api.WorkerMergeOutlook{"a": api.WorkerMergeOutlookJudged, "b": api.WorkerMergeOutlookUnknown}
	for _, e := range plan.Entries {
		if failed := e.JobID == "b"; e.Position == 0 || errors.Is(e.Unjudged, unreadable) != failed || (e.Order == "") != failed || e.Merge != outlook[e.JobID] {
			t.Errorf("%s reads %+v", e.JobID, e)
		}
	}
}

// What a landing wants first holds the promise back and keeps the result's
// place, for a superseded round as for a current one.
func TestWhatALandingNeedsHoldsItBack(t *testing.T) {
	job := func(id string) api.WorkerTask {
		return api.WorkerTask{ID: id, ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending}
	}
	tasks := []api.WorkerTask{job("lands"), job("conflicts"), job("waits"), job("lost")}
	results := map[string]overlayplan.Result{}
	for _, task := range tasks {
		results[task.ID] = overlayplan.Result{Handle: "h-" + task.ID, Worker: task.ID, WorkerID: "w-" + task.ID, Round: 1}
	}
	unreadable := errors.New("unreadable")
	build := func(merges bool) map[string]overlayplan.Entry {
		plan := overlayplan.Build("s", tasks, overlayplan.Sources{
			Results: results, Merges: merges,
			Judged: judgedBy(tasks, func(task api.WorkerTask) (overlayplan.Judgement, error) {
				switch task.ID {
				case "conflicts":
					return overlayplan.Judgement{Needs: overlayplan.NeedsResolution}, nil
				case "waits":
					return overlayplan.Judgement{Needs: overlayplan.NeedsOthersFirst, After: []string{"lands"}}, nil
				case "lost":
					return overlayplan.Judgement{}, unreadable
				}
				return overlayplan.Judgement{}, nil
			}),
		})
		out := map[string]overlayplan.Entry{}
		for _, e := range plan.Entries {
			out[e.JobID] = e
		}
		return out
	}
	asked := build(true)
	for id, want := range map[string]overlayplan.Reason{
		"lands": "", "conflicts": overlayplan.NeedsResolution, "waits": overlayplan.NeedsOthersFirst, "lost": overlayplan.ReasonUnreadable,
	} {
		e := asked[id]
		if e.Waits() != want || e.Promotable != (want == "") || e.Position == 0 {
			t.Errorf("%s waits for %q, promotable %v, at %d; want %q and a place", id, e.Waits(), e.Promotable, e.Position, want)
		}
	}
	if got := asked["waits"].BlockedBy; !slices.Equal(got, []string{"h-lands"}) {
		t.Errorf("the result that waits is held back by %v", got)
	}
	for id, e := range build(false) {
		if !e.Promotable || e.Needs != "" {
			t.Errorf("a plan that did not ask about landings says %s needs %q", id, e.Needs)
		}
	}
}
