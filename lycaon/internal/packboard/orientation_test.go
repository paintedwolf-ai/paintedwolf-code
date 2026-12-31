package packboard_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestIncompleteOrientationCannotAssertRepositoryEmptiness(t *testing.T) {
	brief := api.RepoBrief{GeneratedAt: time.Now(), Incomplete: true}
	if packboard.RepoKnownEmpty(brief) {
		t.Fatal("incomplete discovery became authoritative emptiness")
	}
	brief.FileCount = 3
	if line := packboard.FormatRepoLine(brief); !strings.Contains(line, "observed files") || !strings.Contains(line, "incomplete coverage") || strings.Contains(line, "refreshing") {
		t.Fatalf("settled incomplete orientation: %q", line)
	}
}

func TestFormatInjectBodyScopedRespectsBudget(t *testing.T) {
	now := time.Date(2026, 5, 31, 14, 0, 0, 0, time.UTC)
	langs := make([]string, 0, 50)
	for i := 0; i < 50; i++ {
		langs = append(langs, strings.Repeat("x", 20))
	}
	snap := api.BoardSnapshot{
		Repo: api.RepoBrief{Languages: langs, FileCount: 9999},
	}
	lines, _ := packboard.FormatInjectBodyScoped(snap, packboard.InjectScopeFull, false, now, api.MaxBoardInjectChars)
	body := strings.Join(lines, "\n")
	if len(body) > api.MaxBoardInjectChars {
		t.Fatalf("len=%d want <=%d body=%q", len(body), api.MaxBoardInjectChars, body)
	}
}

func TestFormatGitLineNone(t *testing.T) {
	got := packboard.FormatGitLine(&api.BoardGitSlice{Available: false}, api.RepoBrief{})
	if got != packboard.GitNoneOrientationLine {
		t.Fatalf("got %q", got)
	}
}

func TestFormatGitLineNoneEmptyRepoDropsSurveySteer(t *testing.T) {
	emptyRepo := api.RepoBrief{GeneratedAt: time.Date(2026, 5, 31, 14, 0, 0, 0, time.UTC)}
	got := packboard.FormatGitLine(&api.BoardGitSlice{Available: false}, emptyRepo)
	if got != packboard.GitNoneEmptyRepoOrientationLine {
		t.Fatalf("got %q, want %q", got, packboard.GitNoneEmptyRepoOrientationLine)
	}
}

func TestFormatGitLineRepository(t *testing.T) {
	got := packboard.FormatGitLine(&api.BoardGitSlice{Available: true, Branch: "main", Dirty: true, StagedCount: 1, UnstagedCount: 1}, api.RepoBrief{})
	if got != "Git: main · dirty (2)" {
		t.Fatalf("got %q", got)
	}
}

func TestFormatWorktreeLineBound(t *testing.T) {
	got := packboard.FormatWorktreeLine(&api.BoardGitSlice{
		Worktree: &api.BoardGitWorktree{
			Branch: "session/abc", BaseBranch: "main", AheadOfBase: 2, BehindBase: 1, Dirty: true,
		},
	})
	want := "Worktree: session/abc from main · 2 ahead · 1 behind · uncommitted"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestFormatWorktreeLineOmitsWhenUnbound(t *testing.T) {
	if got := packboard.FormatWorktreeLine(&api.BoardGitSlice{}); got != "" {
		t.Fatalf("got %q", got)
	}
	if got := packboard.FormatWorktreeLine(nil); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestFormatGitLineUnchangedWithWorktree(t *testing.T) {
	git := &api.BoardGitSlice{Available: true, Branch: "main", Dirty: false}
	before := packboard.FormatGitLine(git, api.RepoBrief{})
	git.Worktree = &api.BoardGitWorktree{Branch: "session/x", BaseBranch: "main", AheadOfBase: 1}
	after := packboard.FormatGitLine(git, api.RepoBrief{})
	if before != after {
		t.Fatalf("FormatGitLine changed: %q -> %q", before, after)
	}
}

func TestFormatOtherReposLineOmitsClean(t *testing.T) {
	got := packboard.FormatOtherReposLine(&api.BoardGitSlice{
		Others: []api.BoardGitRepoLine{
			{RepoID: "r1", Label: "clean", Branch: "main", Dirty: false},
			{RepoID: "r2", Label: "beta", Branch: "feat", Dirty: true, StagedCount: 1, UnstagedCount: 1},
		},
		OthersTruncated: 1,
	})
	want := "Other repos: beta feat · dirty (2) · +1 more"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestFormatOtherReposLineEmptyWhenAllClean(t *testing.T) {
	got := packboard.FormatOtherReposLine(&api.BoardGitSlice{
		Others: []api.BoardGitRepoLine{{RepoID: "r1", Label: "beta", Branch: "main", Dirty: false}},
	})
	if got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestFormatRepoLine(t *testing.T) {
	got := packboard.FormatRepoLine(api.RepoBrief{Languages: []string{"Go", "TypeScript"}, FileCount: 42})
	if got != "Repo: 42 files · Go+TypeScript" {
		t.Fatalf("got %q", got)
	}
	// Unmeasured briefs omit the repository line.
	if line := packboard.FormatRepoLine(api.RepoBrief{FileCount: 0}); line != "" {
		t.Fatalf("uncomputed repo line = %q, want empty string", line)
	}
	// Measured empty workspace states emptiness explicitly.
	measuredEmpty := api.RepoBrief{GeneratedAt: time.Date(2026, 5, 31, 14, 0, 0, 0, time.UTC)}
	if line := packboard.FormatRepoLine(measuredEmpty); line != packboard.RepoEmptyOrientationLine {
		t.Fatalf("measured empty repo line = %q, want %q", line, packboard.RepoEmptyOrientationLine)
	}
}

func TestBuildOrientationLinesIncludesRepoLine(t *testing.T) {
	lines := packboard.BuildOrientationLines(api.BoardSnapshot{
		Host: &api.BoardHostSlice{
			OS:              "darwin",
			Arch:            "arm64",
			ExecutionTarget: api.ExecutionTargetLocal,
			Shell:           true,
		},
		Repo: api.RepoBrief{Languages: []string{"Go"}, FileCount: 7},
	}, packboard.OrientOpts{Now: time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)})
	for _, line := range lines {
		if line == "Host: darwin/arm64 · local sidecar · shell" {
			goto foundHost
		}
	}
	t.Fatalf("lines = %v missing Host line", lines)
foundHost:
	for _, line := range lines {
		if line == "Repo: 7 files · Go" {
			return
		}
	}
	t.Fatalf("lines = %v", lines)
}

func TestFormatScansLineFailedShowsError(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	line := packboard.FormatScansLine(&api.BoardScanSummary{
		Status:        api.CodeScanStatusFailed,
		Categories:    []api.ScanCategory{api.ScanCategorySecurity},
		FindingsCount: 0,
		Error:         "no scanner for categories [all]",
		CreatedAt:     now.Add(-time.Minute),
		CompletedAt:   &now,
	}, nil, "", now)
	if !strings.Contains(line, "failed") {
		t.Fatalf("line = %q", line)
	}
	if !strings.Contains(line, "err:") {
		t.Fatalf("line = %q", line)
	}
}

func TestFormatScansLineCompleteShowsRuleWarning(t *testing.T) {
	now := time.Date(2026, 6, 18, 12, 0, 0, 0, time.UTC)
	completed := now.Add(-4 * time.Minute)
	line := packboard.FormatScansLine(&api.BoardScanSummary{
		Status:         api.CodeScanStatusComplete,
		Categories:     []api.ScanCategory{api.ScanCategorySecurity},
		FindingsCount:  0,
		WarningSummary: []api.ScanWarningSummary{{Kind: api.ScanWarningRuleParseError, Count: 1, Rules: 1}},
		CreatedAt:      completed,
		CompletedAt:    &completed,
	}, nil, "", now)
	if !strings.Contains(line, "complete") || strings.Contains(line, "clean") {
		t.Fatalf("line = %q", line)
	}
	if !strings.Contains(line, "warn:") || !strings.Contains(line, "1 analysis limitation") {
		t.Fatalf("line = %q", line)
	}
	if strings.Contains(line, "scan_summary") {
		t.Fatalf("line still mentions retired scan_summary: %q", line)
	}

	withPass := packboard.ScanCoverageQuery("'$PW_ROOT_DB'", "pass-42")
	wantWithPass := "sqlite3 -readonly '$PW_ROOT_DB' 'SELECT c.scan_id, c.scanner, c.warning_kind, c.path, c.line, c.construct, c.detail FROM scan_coverage c JOIN scan_runs r ON r.scan_id = c.scan_id WHERE r.pass_id = '\\''pass-42'\\'''"
	if withPass != wantWithPass {
		t.Fatalf("ScanCoverageQuery with pass =\n%q\nwant:\n%q", withPass, wantWithPass)
	}
	quotedPass := packboard.ScanCoverageQuery("'$PW_ROOT_DB'", "pass'42")
	if !strings.Contains(quotedPass, `WHERE r.pass_id = '\''pass'\'''\''42'\'''`) {
		t.Fatalf("ScanCoverageQuery did not SQL+shell escape quote in pass_id: %q", quotedPass)
	}
	withoutPass := packboard.ScanCoverageQuery("'$PW_ROOT_DB'", "")
	wantWithoutPass := "sqlite3 -readonly '$PW_ROOT_DB' 'SELECT scan_id, scanner, warning_kind, path, line, construct, detail FROM scan_coverage'"
	if withoutPass != wantWithoutPass {
		t.Fatalf("ScanCoverageQuery without pass = %q, want %q", withoutPass, wantWithoutPass)
	}
	if got := packboard.ScanCoverageQuery("", "pass-42"); got != "" {
		t.Fatalf("empty operand returned %q", got)
	}
	if got := packboard.ScanCoverageQuery("'$PW_ROOT_DB'", "pass\x00bad"); got != "" {
		t.Fatalf("NUL pass_id returned %q", got)
	}
}

func TestFormatScansLineIncludesHeadAndStaleHint(t *testing.T) {
	now := time.Date(2026, 7, 12, 18, 0, 0, 0, time.UTC)
	completed := now.Add(-4 * time.Minute)
	line := packboard.FormatScansLine(&api.BoardScanSummary{
		AssessmentID:  "53560832-f225-4f80-9251-d63e500b9d0b",
		Status:        api.CodeScanStatusComplete,
		HeadShort:     "fbc47ebc",
		Categories:    []api.ScanCategory{api.ScanCategorySecurity},
		FindingsCount: 622,
		FindingsByLevel: map[string]int{
			string(api.FindingLevelCritical): 2,
			string(api.FindingLevelMedium):   5,
		},
		TopLocations: []api.BoardScanTopLocation{{URI: "electron/index.cjs", StartLine: 288}},
		CreatedAt:    completed,
		CompletedAt:  &completed,
	}, nil, "deadbeef", now)
	for _, want := range []string{"assessment 53560832", "head fbc47ebc", "622 findings", "2err 5warn", "top: electron/index.cjs:288", "stale vs git"} {
		if !strings.Contains(line, want) {
			t.Fatalf("line = %q missing %q", line, want)
		}
	}
}

func TestFormatScansLineZeroFindingsCleanWithHead(t *testing.T) {
	now := time.Date(2026, 7, 12, 18, 0, 0, 0, time.UTC)
	line := packboard.FormatScansLine(&api.BoardScanSummary{
		Status:        api.CodeScanStatusComplete,
		HeadShort:     "abc12345",
		FindingsCount: 0,
		CreatedAt:     now,
		CompletedAt:   &now,
	}, nil, "abc12345", now)
	if !strings.Contains(line, "clean") || !strings.Contains(line, "head abc12345") {
		t.Fatalf("line = %q", line)
	}
	if strings.Contains(line, "stale vs git") {
		t.Fatalf("matching head should not be stale: %q", line)
	}
}

func TestFormatScansLineRegressionTails(t *testing.T) {
	now := time.Date(2026, 7, 13, 12, 0, 0, 0, time.UTC)
	completed := now.Add(-time.Minute)
	summary := &api.BoardScanSummary{
		Status:        api.CodeScanStatusComplete,
		Categories:    []api.ScanCategory{api.ScanCategorySecurity},
		FindingsCount: 5,
		CreatedAt:     completed,
		CompletedAt:   &completed,
	}
	cases := []struct {
		name    string
		compare *api.BoardScanCompareSlice
		want    string
	}{
		{
			name: "+2 new medium",
			compare: &api.BoardScanCompareSlice{
				BaselineAssessmentID: "a1b2c3d4-1111-2222-3333-444455556666",
				NewCount:             2,
				NewByLevel:           map[string]int{string(api.FindingLevelMedium): 2},
			},
			want: "+2 new",
		},
		{
			name: "regression critical",
			compare: &api.BoardScanCompareSlice{
				BaselineAssessmentID: "a1b2c3d4-1111-2222-3333-444455556666",
				NewCount:             1,
				NewByLevel:           map[string]int{string(api.FindingLevelCritical): 1},
			},
			want: "regression · +1 critical",
		},
		{
			name: "resolved only",
			compare: &api.BoardScanCompareSlice{
				BaselineAssessmentID: "a1b2c3d4-1111-2222-3333-444455556666",
				ResolvedCount:        2,
			},
			want: "−2 resolved",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			line := packboard.FormatScansLine(summary, tc.compare, "", now)
			if !strings.Contains(line, tc.want) {
				t.Fatalf("line = %q want contains %q", line, tc.want)
			}
			if !strings.Contains(line, "prior assessment a1b2c3d4") {
				t.Fatalf("line = %q want prior assessment short id", line)
			}
		})
	}
}

func TestFormatScansDetailLinesIncludesTopNewStubs(t *testing.T) {
	now := time.Date(2026, 7, 13, 12, 0, 0, 0, time.UTC)
	completed := now.Add(-time.Minute)
	lines := packboard.FormatScansDetailLines(&api.BoardScansSlice{
		CurrentAssessment: &api.BoardScanSummary{
			Status:        api.CodeScanStatusComplete,
			Categories:    []api.ScanCategory{api.ScanCategorySecurity},
			FindingsCount: 2,
			FindingsByKind: map[string]int{
				string(api.FindingKindSecret): 2,
			},
			CreatedAt:   completed,
			CompletedAt: &completed,
		},
		Compare: &api.BoardScanCompareSlice{
			NewCount: 1,
			TopNew: []api.BoardScanCompareStub{
				{File: "secrets.env", RuleID: "gitleaks:token"},
			},
		},
	}, "", now)
	body := strings.Join(lines, "\n")
	if !strings.Contains(body, "secrets.env:gitleaks:token") {
		t.Fatalf("detail lines = %q", body)
	}
}

func TestBuildOrientationLinesOmitsEmptyRepo(t *testing.T) {
	lines := packboard.BuildOrientationLines(api.BoardSnapshot{
		Repo: api.RepoBrief{},
	}, packboard.OrientOpts{Now: time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)})
	for _, line := range lines {
		if strings.HasPrefix(line, "Repo:") {
			t.Fatalf("unexpected repo line: %q", line)
		}
	}
}

// The coordinator addresses workers by name and results by handle, so no
// board line, in any scope, carries a job id or a prefix of one.
func TestBoardOrientationNamesNoJob(t *testing.T) {
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	job := func(n int) string { return fmt.Sprintf("%08x-1111-4111-8111-111111111111", 0xabc00000+n) }
	var tasks []api.WorkerTask
	for i, status := range []api.WorkerMergeStatus{api.WorkerMergeStatusPending, api.WorkerMergeStatusMerged, api.WorkerMergeStatusRejected, api.WorkerMergeStatusOrphaned, api.WorkerMergeStatusRebasing} {
		tasks = append(tasks, api.WorkerTask{ID: job(i), AgentType: "implementer", Status: api.WorkerStatusComplete, MergeStatus: status, WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/tmp/w"}, ChildSessionID: "child",
			CreatedAt: now, Result: &api.WorkerResult{CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"}}})
	}
	tasks = append(tasks, api.WorkerTask{ID: job(9), AgentType: "repo-researcher", Status: api.WorkerStatusRunning, Brief: "read it", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}})
	workers := api.BoardWorkersSlice{
		"tasks":         tasks,
		"promote_paths": []api.WorkerPromoteJobPathStatus{{WorkerID: job(0), Paths: []api.WorkerPromotePathStatus{{Path: "a.go", Status: api.WorkerPromotePathOutcomeConflict, HunkCount: 1}}}},
		"overlay_merge_plan": &api.OverlayMergePlan{PendingCount: 2, PromoteSequence: []string{"r-docs", "r-fixer"},
			SharedPaths: []api.OverlayMergeSharedPath{{Path: "a.go", OverlayIDs: []string{"r-docs", "r-fixer"}}},
			Entries:     []api.OverlayMergePlanEntry{{OverlayID: "r-docs", Worker: "docs"}, {OverlayID: "r-fixer", Worker: "fixer"}}},
	}
	snap := api.BoardSnapshot{Workers: &workers}
	lines := packboard.BuildOrientationLines(snap, packboard.OrientOpts{Now: now})
	for _, scope := range []packboard.InjectScope{packboard.InjectScopeFull, packboard.InjectScopePulse} {
		body, _ := packboard.FormatInjectBodyScoped(snap, scope, false, now, api.MaxBoardInjectChars)
		lines = append(lines, body...)
	}
	lines = append(lines, packboard.FormatReservedPathsLines([]api.BoardReservationEntry{{Path: "a.go", JobID: job(0), LegLabel: "fix"}})...)
	if len(lines) == 0 {
		t.Fatal("no board lines")
	}
	for _, line := range lines {
		for _, task := range tasks {
			if strings.Contains(line, task.ID[:4]) {
				t.Fatalf("line names job %s: %q", task.ID, line)
			}
		}
	}
}

func TestOverlayMergePlanUnreadDistinctFromEmptyPlan(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	var snap api.BoardSnapshot
	before := packboard.PulseFingerprint(snap, now)

	// No plan: not unread, no Overlay plan line, fingerprint unchanged.
	packboard.EnrichSnapshotOverlay(t.Context(), "s1", &snap, nil, func(context.Context, string, []api.WorkerTask) (*api.OverlayMergePlan, error) {
		return nil, nil
	})
	if packboard.OverlayMergePlanUnread(snap) || packboard.PulseFingerprint(snap, now) != before {
		t.Fatalf("empty plan marked unread=%v", packboard.OverlayMergePlanUnread(snap))
	}
	for _, line := range packboard.BuildOrientationLines(snap, packboard.OrientOpts{Now: now}) {
		if strings.Contains(line, "Overlay plan:") {
			t.Fatalf("empty plan emitted overlay plan line: %q", line)
		}
	}

	// Unreadable plan: marked unread, fingerprint changes, and orientation reports unavailable.
	packboard.EnrichSnapshotOverlay(t.Context(), "s1", &snap, nil, func(context.Context, string, []api.WorkerTask) (*api.OverlayMergePlan, error) {
		return nil, errors.New("round store unreadable")
	})
	if !packboard.OverlayMergePlanUnread(snap) || packboard.PulseFingerprint(snap, now) == before {
		t.Fatalf("unreadable plan did not mark unread or update pulse")
	}
	foundUnavailable := false
	for _, line := range packboard.BuildOrientationLines(snap, packboard.OrientOpts{Now: now}) {
		if line == "Overlay plan: unavailable" {
			foundUnavailable = true
		}
	}
	if !foundUnavailable {
		t.Fatalf("unreadable plan missing 'Overlay plan: unavailable' line")
	}
}

func TestNamedWorkerOrientationAndPulseFingerprint(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	workers := []api.BoardWorker{
		{
			Name: "asker", AgentType: "implementer", ScopeMode: "write",
			WorkspaceState: "retained", State: api.WorkerStateAsking,
			Reason: "pending_decision", Question: "Which schema?",
		},
		{
			Name: "fixer", AgentType: "implementer", ScopeMode: "write",
			LatestJobID: "job-fixer", WorkspaceState: "refreshed", State: api.WorkerStateDelivered,
			ResultHandle: "res-1", ResultDisposition: api.WorkerResultOpen,
			ChangedPaths: []string{"pkg/a.go"}, ChangedOmitted: 1, About: "fix parser",
		},
	}
	for i := range 12 {
		workers = append(workers, api.BoardWorker{
			Name: fmt.Sprintf("scout-%02d", i), State: api.WorkerStateWorking, WorkspaceState: "shared",
		})
	}
	snap := api.BoardSnapshot{
		Workers: &api.BoardWorkersSlice{
			"workers": workers,
			"changed_summaries": map[string]api.ChangedPathSummary{
				"job-fixer": {
					Files:              2,
					Groups:             []api.ChangedPathGroup{{Segment: "pkg", Files: 1}},
					GroupsOmitted:      1,
					GroupsOmittedFiles: 1,
					Sample:             []string{"pkg/a.go"},
					Omitted:            1,
				},
			},
		},
	}
	lines := packboard.BuildOrientationLines(snap, packboard.OrientOpts{Now: now, IncludeDetail: true})
	joined := strings.Join(lines, "\n")
	for _, want := range []string{"Worker: asker · implementer · asking:pending_decision · retained · ask: Which schema?", "Worker: fixer · implementer · delivered · refreshed · res-1:open · changed: 2 files [pkg:1, +1 groups] pkg/a.go (+1) · fix parser"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("orientation missing %q in:\n%s", want, joined)
		}
	}
	injectLines := packboard.BuildInjectLines(snap, packboard.InjectScopeFull, packboard.OrientOpts{Now: now, IncludeDetail: true})
	if len(injectLines) == 0 {
		t.Fatal("inject lines empty")
	}
	fp1 := packboard.PulseFingerprint(snap, now)
	workers[1].WorkspaceState = "reset"
	fp2 := packboard.PulseFingerprint(api.BoardSnapshot{
		Workers: &api.BoardWorkersSlice{"workers": workers},
	}, now)
	if fp1 == fp2 || !strings.Contains(packboard.NamedWorkerPulseSig(workers), "omitted:2") {
		t.Fatalf("pulse fingerprint did not track workspace_state or omitted count: %s vs %s", fp1, fp2)
	}
}

func TestEnrichSnapshotOverlayPropagatesMergePlanError(t *testing.T) {
	wantErr := errors.New("merge plan failed")
	snap := &api.BoardSnapshot{}
	err := packboard.EnrichSnapshotOverlay(t.Context(), "sess-1", snap, nil, func(context.Context, string, []api.WorkerTask) (*api.OverlayMergePlan, error) {
		return nil, wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("EnrichSnapshotOverlay err = %v, want %v", err, wantErr)
	}
	if err := packboard.EnrichSnapshotOverlay(t.Context(), "sess-1", nil, nil, nil); err != nil {
		t.Fatalf("EnrichSnapshotOverlay(nil) err = %v, want nil", err)
	}
}

func TestFormatScansDetailLinesIncludesLatestAttemptWithoutFindingsByKind(t *testing.T) {
	now := time.Date(2026, 7, 13, 12, 0, 0, 0, time.UTC)
	completed := now.Add(-10 * time.Minute)
	failedAt := now.Add(-1 * time.Minute)
	lines := packboard.FormatScansDetailLines(&api.BoardScansSlice{
		CurrentAssessment: &api.BoardScanSummary{
			AssessmentID:  "11111111-1111-1111-1111-111111111111",
			Status:        api.CodeScanStatusComplete,
			FindingsCount: 0,
			CreatedAt:     completed,
			CompletedAt:   &completed,
		},
		LatestAttempt: &api.BoardScanSummary{
			AssessmentID: "22222222-2222-2222-2222-222222222222",
			Status:       api.CodeScanStatusFailed,
			Error:        "scanner timed out",
			CreatedAt:    failedAt,
		},
	}, "", now)
	if len(lines) != 2 {
		t.Fatalf("lines = %#v, want 2 (current assessment + latest failed attempt)", lines)
	}
	if !strings.Contains(lines[1], "Latest scan attempt:") || !strings.Contains(lines[1], "scanner timed out") {
		t.Fatalf("latest attempt line = %q, want Latest scan attempt with error", lines[1])
	}
}

func TestPulseFingerprintReflectsMergeCountsAndLandingOrder(t *testing.T) {
	now := time.Date(2026, 7, 13, 12, 0, 0, 0, time.UTC)
	baseTasks := []api.WorkerTask{
		{ID: "job-1", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending},
		{ID: "job-2", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending},
	}
	basePlan := &api.OverlayMergePlan{
		PendingCount:    2,
		PromoteSequence: []string{"ov-a", "ov-b"},
		Entries: []api.OverlayMergePlanEntry{
			{OverlayID: "ov-a", Worker: "alpha"},
			{OverlayID: "ov-b", Worker: "beta"},
		},
	}
	makeSnap := func(tasks []api.WorkerTask, plan *api.OverlayMergePlan) api.BoardSnapshot {
		return api.BoardSnapshot{
			Workers: &api.BoardWorkersSlice{
				"tasks":              tasks,
				"overlay_merge_plan": plan,
			},
		}
	}

	fp1 := packboard.PulseFingerprint(makeSnap(baseTasks, basePlan), now)
	if fpRepeat := packboard.PulseFingerprint(makeSnap(baseTasks, basePlan), now); fpRepeat != fp1 {
		t.Fatalf("unchanged board changed fingerprint: %s vs %s", fp1, fpRepeat)
	}

	mergedTasks := []api.WorkerTask{
		{ID: "job-1", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusMerged},
		{ID: "job-2", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending},
	}
	if fpMerged := packboard.PulseFingerprint(makeSnap(mergedTasks, basePlan), now); fpMerged == fp1 {
		t.Fatalf("changing ended worker merge counts did not change PulseFingerprint: %s", fp1)
	}

	reorderedPlan := &api.OverlayMergePlan{
		PendingCount:    2,
		PromoteSequence: []string{"ov-b", "ov-a"},
		Entries:         basePlan.Entries,
	}
	if fpReordered := packboard.PulseFingerprint(makeSnap(baseTasks, reorderedPlan), now); fpReordered == fp1 {
		t.Fatalf("changing overlay landing order did not change PulseFingerprint: %s", fp1)
	}
}
