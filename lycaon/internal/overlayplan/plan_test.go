package overlayplan_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/pkg/api"
)

func testResultFiles(task api.WorkerTask) (overlayplan.ResultFiles, error) {
	if task.Result != nil && task.Result.ChangeReport != nil && len(task.Result.ChangeReport.ChangedPaths) > 0 {
		return overlayplan.ResultFiles{Paths: task.Result.ChangeReport.ChangedPaths}, nil
	}
	return overlayplan.ResultFiles{Paths: task.TouchedPaths}, nil
}

func mustBuildPlan(t *testing.T, sessionID string, tasks []api.WorkerTask, in overlayplan.Inputs) api.OverlayMergePlan {
	t.Helper()
	if in.ResultFiles == nil {
		in.ResultFiles = testResultFiles
	}
	plan, err := overlayplan.Build(sessionID, tasks, in)
	if err != nil {
		t.Fatalf("overlayplan.Build failed: %v", err)
	}
	return plan
}

func TestBuildOverlayMergePlanPromoteSequenceFromBlockedBy(t *testing.T) {
	tasks := []api.WorkerTask{
		{ID: "job-themes", ParentSessionID: "sess-1", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Scope:  &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"suggested.py"}},
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"themes.py"}}}, WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/tmp/o1"}},
		{ID: "job-timing", ParentSessionID: "sess-1", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"prompt.py"}}}, WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/tmp/o2"}},
		{ID: "job-history", ParentSessionID: "sess-1", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"history.py"}}}, WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/tmp/o3"}},
		{ID: "job-alias", ParentSessionID: "sess-1", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"prompt.py", "history.py", "aliases.py"}}}, WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/tmp/o4"}},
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
		"job-themes": {Worker: "themes", Handle: "r-themes", CanPromote: true}, "job-timing": {Worker: "timing", Handle: "r-timing", CanPromote: true},
		"job-history": {Worker: "history", Handle: "r-history", CanPromote: true}, "job-alias": {Worker: "alias", Handle: "r-alias", CanPromote: true},
	}
	plan := mustBuildPlan(t, "sess-1", tasks, overlayplan.Inputs{Preview: preview, Latest: latest})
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

func TestOverlayPlansOnlyPreviewRecognizedLiveJobs(t *testing.T) {
	t.Parallel()
	var eligible, excluded []api.WorkerTask
	latest := make(map[string]overlayplan.LatestResult)
	expected := make(map[string]string)
	expectedPromotable := make(map[string]bool)
	for _, status := range append(api.AllWorkerMergeStatusValues(), "", "future") {
		id := "job-" + string(status)
		task := api.WorkerTask{ID: id, ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: status}
		canPromote := status == api.WorkerMergeStatusPending
		latest[id] = overlayplan.LatestResult{Handle: "result-" + id, CanPromote: canPromote}
		if slices.Contains(api.WorkerMergeStatusInFlightValues(), status) {
			eligible = append(eligible, task)
			expected[id] = latest[id].Handle
			expectedPromotable[id] = canPromote
			task.Status = api.WorkerStatusRunning
			task.ID += "-active"
			latest[task.ID] = overlayplan.LatestResult{Handle: "result-" + task.ID, CanPromote: canPromote}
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
	empty := mustBuildPlan(t, "s", excluded, overlayplan.Inputs{Preview: preview, Latest: latest})
	if empty.PendingCount != 0 || len(empty.Entries) != 0 || len(empty.PromoteSequence) != 0 || len(previewed) != 0 {
		t.Fatalf("excluded tasks entered the plan: %+v", empty)
	}
	plan := mustBuildPlan(t, "s", append(excluded, eligible...), overlayplan.Inputs{Preview: preview, Latest: latest})
	if plan.PendingCount != len(eligible) || len(plan.Entries) != len(eligible) {
		t.Fatalf("mixed plan: %+v", plan)
	}
	for id, handle := range expected {
		if !previewed[id] {
			t.Errorf("missing preview of %q", id)
		}
		inSeq := slices.Contains(plan.PromoteSequence, handle)
		if inSeq != expectedPromotable[id] {
			t.Errorf("promote_sequence contains %q = %v, want %v", id, inSeq, expectedPromotable[id])
		}
	}
}

func TestBuildIncludesFailedAndCanceledUndecidedOverlays(t *testing.T) {
	t.Parallel()
	tasks := []api.WorkerTask{
		{ID: "job-failed", ParentSessionID: "sess-1", Status: api.WorkerStatusFailed, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{Status: "failed", ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"shared.go"}}}, WorkspaceRoot: "/tmp/o1"},
		{ID: "job-canceled", ParentSessionID: "sess-1", Status: api.WorkerStatusCanceled, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{Status: "canceled", ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"shared.go"}}}, WorkspaceRoot: "/tmp/o2"},
	}
	latest := map[string]overlayplan.LatestResult{
		"job-failed":   {Worker: "w1", Handle: "r-failed"},
		"job-canceled": {Worker: "w2", Handle: "r-canceled"},
	}
	plan := mustBuildPlan(t, "sess-1", tasks, overlayplan.Inputs{
		Preview: func(string, string) (overlayplan.PreviewSnapshot, bool) {
			return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderIndependent}, true
		},
		Latest: latest,
	})
	if plan.PendingCount != 2 || len(plan.Entries) != 2 {
		t.Fatalf("expected failed and canceled undecided overlays in plan: %+v", plan)
	}
	if len(plan.SharedPaths) != 1 || plan.SharedPaths[0].Path != "shared.go" {
		t.Fatalf("expected shared path overlap across failed and canceled overlays: %+v", plan.SharedPaths)
	}
	if len(plan.PromoteSequence) != 0 {
		t.Fatalf("failed and canceled overlays should not be auto-recommended for promotion: %v", plan.PromoteSequence)
	}
}

func TestPromotionRequiresEachSuppliedWorkerGradeToAgree(t *testing.T) {
	t.Parallel()
	task := api.WorkerTask{ID: "job", ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending}
	check := func(want bool) {
		t.Helper()
		plan := mustBuildPlan(t, "s", []api.WorkerTask{task}, overlayplan.Inputs{
			Preview: func(string, string) (overlayplan.PreviewSnapshot, bool) {
				return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderIndependent}, true
			},
			Latest: map[string]overlayplan.LatestResult{"job": {Handle: "result", CanPromote: true}},
		})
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
	plan := mustBuildPlan(t, "sess-1", tasks, overlayplan.Inputs{
		Preview: func(string, string) (overlayplan.PreviewSnapshot, bool) {
			return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderIndependent}, true
		},
		Latest: map[string]overlayplan.LatestResult{"job-partial": {Worker: "a", Handle: "r-a", CanPromote: true}, "job-blocked": {Worker: "b", Handle: "r-b", CanPromote: true}},
	})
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
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: paths}}, WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/tmp/" + id}}
	}
	tasks := []api.WorkerTask{pending("fixer-1", "total.go"), pending("fixer-2", "total.go"), pending("docs-1", "total.go")}
	plan := mustBuildPlan(t, "s", tasks, overlayplan.Inputs{
		Preview: func(_, jobID string) (overlayplan.PreviewSnapshot, bool) {
			if jobID == "fixer-2" {
				return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanAfter, PromoteAfter: []string{"docs-1", "fixer-1"}}, true
			}
			return overlayplan.PreviewSnapshot{}, false
		},
		Latest: map[string]overlayplan.LatestResult{"fixer-2": {Worker: "fixer", Handle: "r-fixer", CanPromote: true}, "docs-1": {Worker: "docs", Handle: "r-docs", CanPromote: true}},
		Prerequisite: func(jobID string) (overlayplan.PrerequisiteResolution, error) {
			switch jobID {
			case "docs-1":
				return overlayplan.PrerequisiteResolution{State: overlayplan.PrerequisiteOpen, Handle: "r-docs"}, nil
			case "fixer-1":
				return overlayplan.PrerequisiteResolution{State: overlayplan.PrerequisiteOpen, Handle: "r-fixer"}, nil
			default:
				return overlayplan.PrerequisiteResolution{State: overlayplan.PrerequisiteUnknown}, nil
			}
		},
	})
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

func TestPromoteSequenceExcludesEntriesWaitingOnNonRecommendedResults(t *testing.T) {
	tasks := []api.WorkerTask{
		{
			ID: "job-failed", ParentSessionID: "s", Status: api.WorkerStatusFailed, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"shared.go"}}}, WorkspaceRoot: "/tmp/failed",
		},
		{
			ID: "job-after-failed", ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"shared.go"}}}, WorkspaceRoot: "/tmp/after",
		},
		{
			ID: "job-transitive", ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"shared.go"}}}, WorkspaceRoot: "/tmp/trans",
		},
		{
			ID: "job-independent", ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"other.go"}}}, WorkspaceRoot: "/tmp/indep",
		},
	}
	latest := map[string]overlayplan.LatestResult{
		"job-failed":       {Worker: "w-failed", Handle: "r-failed", CanPromote: true},
		"job-after-failed": {Worker: "w-after", Handle: "r-after", CanPromote: true},
		"job-transitive":   {Worker: "w-trans", Handle: "r-trans", CanPromote: true},
		"job-independent":  {Worker: "w-indep", Handle: "r-indep", CanPromote: true},
	}
	plan := mustBuildPlan(t, "s", tasks, overlayplan.Inputs{
		Preview: func(_, jobID string) (overlayplan.PreviewSnapshot, bool) {
			switch jobID {
			case "job-after-failed":
				return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanAfter, PromoteAfter: []string{"job-failed"}}, true
			case "job-transitive":
				return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanAfter, PromoteAfter: []string{"job-after-failed"}}, true
			default:
				return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderIndependent}, true
			}
		},
		Latest: latest,
	})
	if plan.PendingCount != 4 {
		t.Fatalf("pending_count = %d, want 4", plan.PendingCount)
	}
	if len(plan.PromoteSequence) != 1 || plan.PromoteSequence[0] != "r-indep" {
		t.Fatalf("promote_sequence = %v, want [r-indep]", plan.PromoteSequence)
	}
}

// A result whose promotion is already in flight (DeriveResult withholds
// OpPromote) remains visible in entries and shared_paths, is excluded from
// promote_sequence, and blocks dependents that wait on it.
func TestBuildExcludesInFlightPromotionAndItsDependentsFromPromoteSequence(t *testing.T) {
	tasks := []api.WorkerTask{
		{
			ID: "job-applying", ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusApplying,
			Result: &api.WorkerResult{Status: "complete", ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"shared.go"}}},
		},
		{
			ID: "job-dependent", ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{Status: "complete", ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"shared.go"}}},
		},
		{
			ID: "job-independent", ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
			Result: &api.WorkerResult{Status: "complete", ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"other.go"}}},
		},
	}
	latest := map[string]overlayplan.LatestResult{
		"job-applying":    {Worker: "w-apply", Handle: "r-apply", CanPromote: false},
		"job-dependent":   {Worker: "w-dep", Handle: "r-dep", CanPromote: true},
		"job-independent": {Worker: "w-indep", Handle: "r-indep", CanPromote: true},
	}
	plan := mustBuildPlan(t, "s", tasks, overlayplan.Inputs{
		Preview: func(_, jobID string) (overlayplan.PreviewSnapshot, bool) {
			if jobID == "job-dependent" {
				return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanAfter, PromoteAfter: []string{"job-applying"}}, true
			}
			return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderIndependent}, true
		},
		Latest: latest,
	})
	if plan.PendingCount != 3 || len(plan.Entries) != 3 {
		t.Fatalf("in-flight overlay must stay visible: pending=%d entries=%d", plan.PendingCount, len(plan.Entries))
	}
	if len(plan.SharedPaths) != 1 || plan.SharedPaths[0].Path != "shared.go" {
		t.Fatalf("shared_paths = %+v, want shared.go", plan.SharedPaths)
	}
	if !slices.Equal(plan.PromoteSequence, []string{"r-indep"}) {
		t.Fatalf("promote_sequence = %v, want [r-indep] (excluding applying and its dependent)", plan.PromoteSequence)
	}
}

func TestBuildReturnsErrorWhenResultFilesUnavailable(t *testing.T) {
	t.Parallel()
	task := api.WorkerTask{ID: "job-1", ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending}
	latest := map[string]overlayplan.LatestResult{"job-1": {Worker: "w1", Handle: "r-1", CanPromote: true}}

	if _, err := overlayplan.Build("s", []api.WorkerTask{task}, overlayplan.Inputs{Latest: latest}); err == nil {
		t.Fatal("expected error when ResultFiles resolver is nil")
	}
	plan, err := overlayplan.Build("s", []api.WorkerTask{task}, overlayplan.Inputs{
		Latest: latest,
		ResultFiles: func(api.WorkerTask) (overlayplan.ResultFiles, error) {
			return overlayplan.ResultFiles{}, errors.New("checkpoint unreadable")
		},
	})
	if err != nil {
		t.Fatalf("Build with single unreadable result: %v", err)
	}
	if !plan.OverlapsUnknown || len(plan.Entries) != 1 || !plan.Entries[0].FilesUnread || len(plan.PromoteSequence) != 0 {
		t.Fatalf("plan = %+v, want OverlapsUnknown=true FilesUnread=true empty PromoteSequence", plan)
	}
}

func TestBuildResolvesPrerequisitesByStoredDisposition(t *testing.T) {
	t.Parallel()
	tasks := []api.WorkerTask{
		{ID: "job-a", ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending},
		{ID: "job-b2", ParentSessionID: "s", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending},
	}
	latest := map[string]overlayplan.LatestResult{
		"job-a":  {Worker: "a", Handle: "r-a", CanPromote: true},
		"job-b2": {Worker: "b", Handle: "r-b2", CanPromote: true},
	}
	preview := func(_, jobID string) (overlayplan.PreviewSnapshot, bool) {
		if jobID == "job-a" {
			return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanAfter, PromoteAfter: []string{"job-b1"}}, true
		}
		return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderIndependent}, true
	}

	t.Run("landed_sibling_marks_preview_stale_for_blocked_by_promote_after_and_sequential", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			snap overlayplan.PreviewSnapshot
		}{
			{
				name: "blocked_by",
				snap: overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanIfFirst, BlockedBy: []string{"job-b1"}},
			},
			{
				name: "promote_after",
				snap: overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderCleanAfter, PromoteAfter: []string{"job-b1"}},
			},
			{
				name: "sequential",
				snap: overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderSequential, PromoteAfter: []string{"job-b1"}},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				plan := mustBuildPlan(t, "s", tasks[:1], overlayplan.Inputs{
					Preview: func(_, jobID string) (overlayplan.PreviewSnapshot, bool) {
						if jobID == "job-a" {
							return tc.snap, true
						}
						return overlayplan.PreviewSnapshot{}, false
					},
					Latest: map[string]overlayplan.LatestResult{"job-a": latest["job-a"]},
					Prerequisite: func(jobID string) (overlayplan.PrerequisiteResolution, error) {
						if jobID == "job-b1" {
							return overlayplan.PrerequisiteResolution{State: overlayplan.PrerequisiteLanded}, nil
						}
						return overlayplan.PrerequisiteResolution{State: overlayplan.PrerequisiteUnknown}, nil
					},
				})
				if !plan.Entries[0].PreviewStale {
					t.Fatalf("%s: entry = %+v, want PreviewStale=true after sibling landed", tc.name, plan.Entries[0])
				}
				if len(plan.Entries[0].PromoteAfter) != 0 || len(plan.Entries[0].BlockedBy) != 0 {
					t.Fatalf("%s: landed sibling should not remain in promote_after/blocked_by: %+v", tc.name, plan.Entries[0])
				}
				if len(plan.PromoteSequence) != 0 {
					t.Fatalf("%s: promote_sequence = %v, want empty until re-previewed", tc.name, plan.PromoteSequence)
				}
			})
		}
	})

	t.Run("carried_by_newer_result_replaces_prerequisite", func(t *testing.T) {
		plan := mustBuildPlan(t, "s", tasks, overlayplan.Inputs{
			Preview: preview,
			Latest:  latest,
			Prerequisite: func(jobID string) (overlayplan.PrerequisiteResolution, error) {
				if jobID == "job-b1" {
					return overlayplan.PrerequisiteResolution{State: overlayplan.PrerequisiteOpen, Handle: "r-b2"}, nil
				}
				return overlayplan.PrerequisiteResolution{State: overlayplan.PrerequisiteUnknown}, nil
			},
		})
		if !slices.Equal(plan.PromoteSequence, []string{"r-b2", "r-a"}) {
			t.Fatalf("promote_sequence = %v, want [r-b2 r-a]", plan.PromoteSequence)
		}
	})

	t.Run("unknown_prerequisite_marks_preview_stale_and_withholds_recommendation", func(t *testing.T) {
		plan := mustBuildPlan(t, "s", tasks[:1], overlayplan.Inputs{
			Preview: preview,
			Latest:  map[string]overlayplan.LatestResult{"job-a": latest["job-a"]},
			Prerequisite: func(string) (overlayplan.PrerequisiteResolution, error) {
				return overlayplan.PrerequisiteResolution{State: overlayplan.PrerequisiteUnknown}, nil
			},
		})
		if !plan.Entries[0].PreviewStale {
			t.Fatalf("expected PreviewStale=true, got %+v", plan.Entries[0])
		}
		if len(plan.PromoteSequence) != 0 {
			t.Fatalf("promote_sequence = %v, want empty when prerequisite is unknown", plan.PromoteSequence)
		}
	})
}

func TestBuildOverlayMergePlanMarksSingleUnreadableResultWithoutDroppingOthers(t *testing.T) {
	tasks := []api.WorkerTask{
		{ID: "job-a", ParentSessionID: "sess-1", AgentType: "implementer", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending},
		{ID: "job-b", ParentSessionID: "sess-1", AgentType: "implementer", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending},
		{ID: "job-c", ParentSessionID: "sess-1", AgentType: "implementer", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending},
	}
	latest := map[string]overlayplan.LatestResult{
		"job-a": {Worker: "alpha", Handle: "res-a", Ordinal: 1, CanPromote: true},
		"job-b": {Worker: "beta", Handle: "res-b", Ordinal: 1, CanPromote: true},
		"job-c": {Worker: "gamma", Handle: "res-c", Ordinal: 1, CanPromote: true},
	}
	preview := func(_, jobID string) (overlayplan.PreviewSnapshot, bool) {
		if jobID == "job-b" {
			return overlayplan.PreviewSnapshot{
				PromoteOrder: api.WorkerPromoteOrderSequential,
				PromoteAfter: []string{"job-a"},
			}, true
		}
		return overlayplan.PreviewSnapshot{PromoteOrder: api.WorkerPromoteOrderIndependent}, true
	}

	plan, err := overlayplan.Build("sess-1", tasks, overlayplan.Inputs{
		Preview: preview,
		Latest:  latest,
		ResultFiles: func(task api.WorkerTask) (overlayplan.ResultFiles, error) {
			switch task.ID {
			case "job-a", "job-b":
				return overlayplan.ResultFiles{Paths: []string{"shared.go"}}, nil
			default:
				return overlayplan.ResultFiles{}, errors.New("overlay workspace unavailable")
			}
		},
	})
	if err != nil {
		t.Fatalf("Build with one unreadable result: %v", err)
	}
	if !plan.OverlapsUnknown || plan.PendingCount != 3 {
		t.Fatalf("plan = %+v, want OverlapsUnknown=true PendingCount=3", plan)
	}
	if !slices.Equal(plan.PromoteSequence, []string{"res-a", "res-b"}) {
		t.Fatalf("promote_sequence = %v, want [res-a res-b]", plan.PromoteSequence)
	}
	if len(plan.SharedPaths) != 1 || plan.SharedPaths[0].Path != "shared.go" || !slices.Equal(plan.SharedPaths[0].OverlayIDs, []string{"res-a", "res-b"}) {
		t.Fatalf("shared_paths = %+v, want shared.go for [res-a res-b]", plan.SharedPaths)
	}
	var entryC api.OverlayMergePlanEntry
	for _, e := range plan.Entries {
		if e.OverlayID == "res-c" {
			entryC = e
		}
	}
	if entryC.OverlayID != "res-c" || !entryC.FilesUnread || len(entryC.ChangedPaths) != 0 {
		t.Fatalf("unread entry = %+v, want FilesUnread=true and no ChangedPaths", entryC)
	}

	// A canceled context still fails the whole plan.
	if _, err := overlayplan.Build("sess-1", tasks, overlayplan.Inputs{
		Preview: preview,
		Latest:  latest,
		ResultFiles: func(task api.WorkerTask) (overlayplan.ResultFiles, error) {
			if task.ID == "job-c" {
				return overlayplan.ResultFiles{}, context.Canceled
			}
			return overlayplan.ResultFiles{Paths: []string{"shared.go"}}, nil
		},
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Build with canceled context err = %v, want context.Canceled", err)
	}
}
