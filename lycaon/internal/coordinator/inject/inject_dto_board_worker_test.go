package inject

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBuildWorkerLegInjectData(t *testing.T) {
	data := BuildWorkerLegInjectData(WorkerLegContext{
		LegID:              "leg-1",
		WorkflowID:         "wf",
		PhaseID:            "implement",
		CompletionCriteria: []string{"tests pass"},
		Checklist:          []string{"step one"},
	})
	if data.LegID != "leg-1" || len(data.Checklist) != 1 || data.Checklist[0].Index != 1 {
		t.Fatalf("data = %+v", data)
	}
}

func TestRenderWorkerLegInject(t *testing.T) {
	renderer := testInjectRenderer(t)
	block, err := RenderWorkerLegInject(context.Background(), renderer, testWorkerReader(t), "sess-inject-test", WorkerLegContext{
		LegID:     "leg-1",
		PhaseID:   "implement",
		Checklist: []string{"do work"},
	})
	testutil.FailErr(t, "RenderWorkerLegInject failed", err)
	for _, want := range []string{WorkerLegInjectSentinel, "## Assignment", "leg-1", "phase_id: implement"} {
		if !strings.Contains(block, want) {
			t.Fatalf("missing %q in block = %q", want, block)
		}
	}
	if strings.Contains(block, "## Sibling notes") {
		t.Fatalf("sibling notes block rendered with no notes: %q", block)
	}
}

func TestRenderWorkerLegInjectWorkspaceKindMatrix(t *testing.T) {
	renderer := testInjectRenderer(t)
	cases := []struct {
		name             string
		ctx              WorkerLegContext
		wantProjectLine  bool
		wantIsolatedLine bool
		wantReviewBlock  bool
	}{
		{
			name:            "project",
			ctx:             WorkerLegContext{LegID: "leg-p", WorkspaceKind: api.WorkerWorkspaceKindProject},
			wantProjectLine: true,
		},
		{
			name:             "own_folder",
			ctx:              WorkerLegContext{LegID: "leg-o", WorkspaceKind: api.WorkerWorkspaceKindOwnFolder, RequiresIsolation: true},
			wantIsolatedLine: true,
		},
		{
			name:            "reviewed_state",
			ctx:             WorkerLegContext{LegID: "leg-r", WorkspaceKind: api.WorkerWorkspaceKindReviewedState, ReviewHandle: "res-1", ReviewWorker: "builder"},
			wantReviewBlock: true,
		},
		{
			name: "unreadable",
			ctx:  WorkerLegContext{LegID: "leg-u", WorkspaceKind: api.WorkerWorkspaceKindUnreadable},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			block, err := RenderWorkerLegInject(context.Background(), renderer, testWorkerReader(t), "sess-inject-matrix", tc.ctx)
			testutil.FailErr(t, "RenderWorkerLegInject", err)
			hasProject := strings.Contains(block, "read scope: full project")
			hasIsolated := strings.Contains(block, "requires_isolation: true")
			hasReview := strings.Contains(block, "## Review subject")
			if hasProject != tc.wantProjectLine || hasIsolated != tc.wantIsolatedLine || hasReview != tc.wantReviewBlock {
				t.Fatalf("%s: project=%v isolated=%v review=%v, want (%v,%v,%v)\n%s", tc.name, hasProject, hasIsolated, hasReview, tc.wantProjectLine, tc.wantIsolatedLine, tc.wantReviewBlock, block)
			}
		})
	}
}

func TestRenderWorkerLegInjectSiblingNotes(t *testing.T) {
	renderer := testInjectRenderer(t)
	block, err := RenderWorkerLegInject(context.Background(), renderer, testWorkerReader(t), "sess-inject-test", WorkerLegContext{
		LegID: "leg-1",
		SiblingNotes: []SiblingNote{
			{Agent: "repo-researcher", Summary: "config in resolve.go:40", Ref: "resolve.go:40"},
		},
	})
	testutil.FailErr(t, "RenderWorkerLegInject failed", err)
	for _, want := range []string{"**repo-researcher:**", "config in resolve.go:40", "(resolve.go:40)"} {
		if !strings.Contains(block, want) {
			t.Fatalf("missing %q in block = %q", want, block)
		}
	}
}

// Reserved paths reach the worker leg block as the supplied values, and only
// when a sibling holds one.
func TestRenderWorkerLegInjectReservedPaths(t *testing.T) {
	hold := ReservedPath{Path: "reserved/sentinel-path.go", Worker: "sentinel-worker", LegLabel: "sentinel-leg-label"}
	legCtx := WorkerLegContext{LegID: "leg-b", Checklist: []string{"work"}, ReservedPaths: []ReservedPath{hold}}
	data := BuildWorkerLegInjectData(legCtx)
	if len(data.ReservedPaths) != 1 || data.ReservedPaths[0] != ReservedPathView(hold) {
		t.Fatalf("reserved paths = %+v", data.ReservedPaths)
	}
	renderer := testInjectRenderer(t)
	reader := testWorkerReader(t)
	block, err := RenderWorkerLegInject(context.Background(), renderer, reader, "sess-inject-test", legCtx)
	testutil.FailErr(t, "RenderWorkerLegInject failed", err)
	for _, want := range []string{hold.Path, hold.Worker} {
		if !strings.Contains(block, want) {
			t.Fatalf("missing %q in block = %q", want, block)
		}
	}
	legCtx.ReservedPaths = nil
	block, err = RenderWorkerLegInject(context.Background(), renderer, reader, "sess-inject-test", legCtx)
	testutil.FailErr(t, "RenderWorkerLegInject without reservations failed", err)
	if strings.Contains(block, hold.Path) || strings.Contains(block, hold.Worker) {
		t.Fatalf("reservation rendered with none held: %q", block)
	}
	legCtx.ReservedPathsUnread = true
	unread, err := RenderWorkerLegInject(context.Background(), renderer, reader, "sess-inject-test", legCtx)
	testutil.FailErr(t, "RenderWorkerLegInject with unread reservations failed", err)
	if unread == block {
		t.Fatal("holds that could not be read look like no holds")
	}
}

func testCoordReader(t *testing.T) prompts.Reader {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	r, err := prompts.NewReader(promptstest.WithRecords(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		HasGit:      true,
		WebSearch:   true,
		SessionMode: "agent",
	}), prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader coordinator", err)
	return r
}

func testWorkerReader(t *testing.T) prompts.Reader {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	r, err := prompts.NewReader(promptstest.WithRecords(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		HasGit:      true,
		WebSearch:   true,
		SessionMode: "agent",
	}), prompts.TurnProjection{
		ProfileID: "implement",
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader worker", err)
	return r
}

func TestRenderBoardOrientationInject_NilRenderer(t *testing.T) {
	_, err := RenderBoardOrientationInject(context.Background(), nil, testCoordReader(t), "sess-inject-test", api.BoardSnapshot{}, packboard.InjectScopeFull, false, true, time.Now())
	if err == nil {
		t.Fatalf("err = %v", err)
	}
}

func TestRenderBoardOrientationInject_ZeroReaderFailsClosed(t *testing.T) {
	renderer := testInjectRenderer(t)
	_, err := RenderBoardOrientationInject(context.Background(), renderer, prompts.Reader{}, "sess-inject-test", api.BoardSnapshot{}, packboard.InjectScopeFull, false, true, time.Now())
	if err == nil {
		t.Fatal("expected zero Reader to fail closed")
	}
}

func TestBuildBoardInjectData(t *testing.T) {
	now := time.Date(2026, 5, 31, 14, 0, 0, 0, time.UTC)
	snap := api.BoardSnapshot{
		Repo: api.RepoBrief{Languages: []string{"Go"}, FileCount: 12},
		Git:  &api.BoardGitSlice{Available: true, Branch: "main", Dirty: true, StagedCount: 1, UnstagedCount: 2},
	}
	data := BuildBoardInjectData(testCoordReader(t), snap, packboard.InjectScopeFull, false, true, now)
	if data.NowLine == "" || !strings.HasPrefix(data.NowLine, "Now: ") {
		t.Fatalf("now_line = %q", data.NowLine)
	}
	if len(data.Lines) == 0 {
		t.Fatal("expected orientation lines")
	}
}

func TestBuildBoardInjectDataPulseOmitsStableLines(t *testing.T) {
	now := time.Date(2026, 5, 31, 14, 0, 0, 0, time.UTC)
	snap := api.BoardSnapshot{
		Repo: api.RepoBrief{Languages: []string{"Go"}, FileCount: 12},
		Git:  &api.BoardGitSlice{Available: false},
	}
	data := BuildBoardInjectData(testCoordReader(t), snap, packboard.InjectScopePulse, false, true, now)
	for _, line := range data.Lines {
		if strings.HasPrefix(line.Text, "Repo:") || strings.HasPrefix(line.Text, "Git:") {
			t.Fatalf("pulse inject leaked stable line %q", line.Text)
		}
	}
}

func TestRenderBoardOrientationInject_CharBudget(t *testing.T) {
	renderer := testInjectRenderer(t)
	now := time.Date(2026, 5, 31, 14, 0, 0, 0, time.UTC)
	langs := make([]string, 0, 50)
	for i := 0; i < 50; i++ {
		langs = append(langs, strings.Repeat("x", 20))
	}
	snap := api.BoardSnapshot{
		Repo:        api.RepoBrief{Languages: langs, FileCount: 9999},
		DetailLevel: api.BoardDetailLevelCompact,
	}
	block, err := RenderBoardOrientationInject(context.Background(), renderer, testCoordReader(t), "sess-inject-test", snap, packboard.InjectScopeFull, false, true, now)
	testutil.FailErr(t, "RenderBoardOrientationInject failed", err)
	packStart := strings.Index(block, packboard.PackBoardSentinel)
	if packStart < 0 {
		t.Fatal("missing pack-board sentinel")
	}
	packBody := strings.TrimSpace(block[packStart+len(packboard.PackBoardSentinel):])
	if len(packBody) > api.MaxBoardInjectChars+4 {
		t.Fatalf("pack body len %d exceeds %d: %q", len(packBody), api.MaxBoardInjectChars, packBody)
	}
}

func TestRenderBoardOrientationInject_PartialWithinBudget(t *testing.T) {
	renderer := testInjectRenderer(t)
	now := time.Date(2026, 10, 15, 7, 1, 0, 0, time.FixedZone("PDT", -7*60*60))
	partial := api.WorkerTask{
		ID: "55504f06-30c7-4b18-b1e8-86a59fb5ffcf", ChildSessionID: "130fee5b-68a4-459d-a288-b0c8a636457b",
		CreatedAt: now, CompletedAt: &now, Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending,
		Result: &api.WorkerResult{CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"}},
	}
	snap := api.BoardSnapshot{
		Host: &api.BoardHostSlice{OS: "darwin", Arch: "arm64", ExecutionTarget: api.ExecutionTargetLocal, Shell: true},
		Repo: api.RepoBrief{Languages: []string{"Python"}, FileCount: 4},
		Git:  &api.BoardGitSlice{Available: false},
		Workers: &api.BoardWorkersSlice{
			"tasks":              []api.WorkerTask{partial},
			"overlay_merge_plan": &overlayplan.Plan{OverlayMergePlan: api.OverlayMergePlan{PendingCount: 1}},
		},
	}
	for _, scope := range []packboard.InjectScope{packboard.InjectScopeFull, packboard.InjectScopePulse} {
		block, err := RenderBoardOrientationInject(context.Background(), renderer, testCoordReader(t), "sess-inject-test", snap, scope, false, true, now)
		testutil.FailErr(t, "RenderBoardOrientationInject", err)
		_, body, found := strings.Cut(block, packboard.InjectSentinel(scope))
		if !found {
			t.Fatalf("missing board sentinel: %s", block)
		}
		body = strings.TrimSpace(body)
		if len(body) > api.MaxBoardInjectChars {
			t.Fatalf("board exceeds budget: %d bytes: %s", len(body), body)
		}
		for _, want := range []string{"Host: darwin/arm64", "Work: 1 partial", "Merge: 1 pending", "Overlay plan: 1 pending"} {
			if !strings.Contains(body, want) {
				t.Fatalf("scope %v missing %q: %s", scope, want, body)
			}
		}
		if scope == packboard.InjectScopeFull && (!strings.Contains(body, "Repo: 4 files · Python") || !strings.Contains(body, "Git: none")) {
			t.Fatalf("full board lost repository orientation: %s", body)
		}
	}
}

func TestRenderBoardOrientationInject_RepoLine(t *testing.T) {
	renderer := testInjectRenderer(t)
	now := time.Date(2026, 5, 31, 14, 0, 0, 0, time.UTC)
	snap := api.BoardSnapshot{
		Repo:        api.RepoBrief{Languages: []string{"Go", "TypeScript"}, FileCount: 142},
		DetailLevel: api.BoardDetailLevelCompact,
	}
	block, err := RenderBoardOrientationInject(context.Background(), renderer, testCoordReader(t), "sess-inject-test", snap, packboard.InjectScopeFull, false, true, now)
	testutil.FailErr(t, "RenderBoardOrientationInject failed", err)
	if !strings.Contains(block, "Repo: 142 files · Go+TypeScript") {
		t.Fatalf("block missing repo line: %q", block)
	}
}

func TestRenderBoardOrientationInject_OmitsEmptyRepo(t *testing.T) {
	renderer := testInjectRenderer(t)
	now := time.Date(2026, 5, 31, 14, 0, 0, 0, time.UTC)
	snap := api.BoardSnapshot{DetailLevel: api.BoardDetailLevelCompact}
	block, err := RenderBoardOrientationInject(context.Background(), renderer, testCoordReader(t), "sess-inject-test", snap, packboard.InjectScopeFull, false, true, now)
	testutil.FailErr(t, "RenderBoardOrientationInject failed", err)
	// The legend can include every board label.
	if strings.Contains(boardLinesOnly(t, block), "Repo:") {
		t.Fatalf("empty repo brief should not render Repo line: %q", block)
	}
}

// boardLinesOnly returns the rendered board, dropping the legend that precedes it.
func boardLinesOnly(t *testing.T, block string) string {
	t.Helper()
	const marker = "<!-- pack-board:v1 -->"
	idx := strings.Index(block, marker)
	if idx < 0 {
		t.Fatalf("board inject carries no %s marker: %q", marker, block)
	}
	return block[idx+len(marker):]
}

func TestRenderWorkerLegInject_MissingSentinel(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	if err := engine.Register("inject/worker-leg.md", "## broken"); err != nil {
		testutil.FailErr(t, "engine.Register failed", err)
	}
	renderer := prompts.NewInjectRenderer(engine)
	_, err := RenderWorkerLegInject(context.Background(), renderer, testWorkerReader(t), "sess-inject-test", WorkerLegContext{LegID: "leg-1"})
	if err == nil || !strings.Contains(err.Error(), WorkerLegInjectSentinel) {
		t.Fatalf("err = %v", err)
	}
}
