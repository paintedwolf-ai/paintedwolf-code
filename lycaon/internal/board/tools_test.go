package board

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testdbseed"
	repotest "github.com/lycaon/lycaon/internal/testsetup/repoinfo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPackBoardToolReturnsSnapshot(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	builder := &SnapshotBuilder{
		Tasks: workertest.NewTasks(t, 10, testdbseed.DefaultProjectID),
		Repo:  repotest.NewProvider(t),
	}
	if err := RegisterBoardTools(reg, ToolDeps{Builder: builder}); err != nil {
		testutil.FailErr(t, "RegisterBoardTools failed", err)
	}

	dir := t.TempDir()
	raw, err := reg.Run(context.Background(), "pack_board", map[string]any{"detail_level": "full"}, tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}},
			ActiveRootID: "r1"},
		Identity: tools.InvocationIdentity{SessionID: "sess-1"},
	})
	testutil.FailErr(t, "reg.Run failed", err)
	var env map[string]any
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}
	if env["board"] == nil || env["now_line"] == "" {
		t.Fatalf("envelope missing board/now_line: %v", env)
	}
	if env["detail_level"] != string(api.BoardDetailLevelFull) {
		t.Fatalf("detail_level = %v", env["detail_level"])
	}
}

// A board that could not read the held paths differs from one without any.
func TestPackBoardToolTellsUnreadHoldsFromNone(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	t.Cleanup(func() { guidance.SetGuidanceRenderer(nil) })
	boards := map[bool]string{}
	for unread, err := range map[bool]error{true: errors.New("store unread"), false: nil} {
		reg := tools.NewDefaultRegistry()
		builder := &SnapshotBuilder{Tasks: workertest.NewTasks(t, 10, testdbseed.DefaultProjectID), Repo: repotest.NewProvider(t),
			ActiveReservations: func(context.Context, string) ([]api.BoardReservationEntry, error) { return nil, err }}
		testutil.FailErr(t, "RegisterBoardTools", RegisterBoardTools(reg, ToolDeps{Builder: builder}))
		raw, runErr := reg.Run(t.Context(), "pack_board", map[string]any{}, tools.ToolContext{
			Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: t.TempDir(), IsPrimary: true}}, ActiveRootID: "r1"},
			Identity: tools.InvocationIdentity{SessionID: "sess-1"},
		})
		testutil.FailErr(t, "pack_board", runErr)
		var view struct {
			Board string `json:"board"`
		}
		testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &view))
		boards[unread] = view.Board
	}
	notice, err := guidance.RenderGuidance(t.Context(), "utility/reserved-paths-unread", nil)
	testutil.FailErr(t, "notice", err)
	if notice = strings.TrimSpace(notice); notice == "" || !strings.HasSuffix(boards[true], notice) || strings.Contains(boards[false], notice) {
		t.Fatalf("unread: %q\nnone: %q", boards[true], boards[false])
	}
}

func TestPackBoardToolFiltersWorkersByPlan(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	builder := &SnapshotBuilder{
		Tasks: workertest.NewTasks(t, 10, testdbseed.DefaultProjectID),
		Repo:  repotest.NewProvider(t),
		NamedWorkers: func(_ context.Context, _ string) ([]api.BoardWorker, error) {
			return []api.BoardWorker{
				{Name: "leg-auth", AgentType: "implementer", State: api.WorkerStatePlanned},
				{Name: "adhoc-1", AgentType: "explore", State: api.WorkerStateWorking},
			}, nil
		},
	}
	_ = packboard.NamedWorkersFromSnapshot
	testutil.FailErr(t, "RegisterBoardTools", RegisterBoardTools(reg, ToolDeps{
		Builder: builder,
		PlanWorkers: func(_ context.Context, _, plan string) (map[string]bool, error) {
			if plan == "plans/auth.md" {
				return map[string]bool{"leg-auth": true}, nil
			}
			return nil, nil
		},
	}))
	dir := t.TempDir()
	raw, err := reg.Run(t.Context(), "pack_board", map[string]any{"plan": "plans/auth.md"}, tools.ToolContext{
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}}, ActiveRootID: "r1"},
		Identity: tools.InvocationIdentity{SessionID: "sess-1"},
	})
	testutil.FailErr(t, "pack_board plan filter", err)
	var view api.BoardView
	testutil.FailErr(t, "decode board view", json.Unmarshal([]byte(raw), &view))
	if len(view.Workers) != 1 || view.Workers[0].Name != "leg-auth" {
		t.Fatalf("plan filter workers = %+v", view.Workers)
	}
}

func TestPackBoardToolRequiresProjectDir(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	builder := &SnapshotBuilder{Repo: repotest.NewProvider(t)}
	if err := RegisterBoardTools(reg, ToolDeps{Builder: builder}); err != nil {
		testutil.FailErr(t, "RegisterBoardTools failed", err)
	}

	_, err := reg.Run(context.Background(), "pack_board", nil, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-1"},
	})
	if err == nil {
		t.Fatal("expected error for missing project_dir")
	}
}

func TestPackBoardSchemaRejectsUnknownArguments(t *testing.T) {
	schemas, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load tool schemas", err)
	reg, err := tools.NewCatalogRegistry(schemas)
	testutil.FailErr(t, "build catalog registry", err)
	testutil.FailErr(t, "register board tools", RegisterBoardTools(reg, ToolDeps{
		Builder: &SnapshotBuilder{Repo: repotest.NewProvider(t)},
	}))
	meta, ok := reg.Meta("pack_board")
	if !ok || meta.ArgsSchema == nil {
		t.Fatal("pack_board schema missing")
	}
	for _, field := range []string{"finding_id", "findings_after"} {
		rej := tools.ValidateCallArguments("pack_board", map[string]any{field: 1}, meta.ArgsSchema, tools.ToolContext{})
		if rej == nil || rej.Code != policycode.ToolArgsInvalid || rej.Data["argument_schema_tool"] != "pack_board" {
			t.Fatalf("%s: reject = %+v", field, rej)
		}
	}
}

func TestPackBoardToolPagesFiftyWorkersAndFiltersBeforePaging(t *testing.T) {
	all := make([]api.BoardWorker, 50)
	planSet := map[string]bool{}
	for i := range all {
		name := fmt.Sprintf("worker-%02d", i+1)
		all[i] = api.BoardWorker{Name: name, AgentType: "implementer", State: api.WorkerStateWorking}
		if i%2 == 0 {
			planSet[name] = true
		}
	}
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register board tools", RegisterBoardTools(reg, ToolDeps{
		Builder: &SnapshotBuilder{
			Tasks:        workertest.NewTasks(t, 10, testdbseed.DefaultProjectID),
			Repo:         repotest.NewProvider(t),
			NamedWorkers: func(_ context.Context, _ string) ([]api.BoardWorker, error) { return all, nil },
		},
		PlanWorkers: func(_ context.Context, _, plan string) (map[string]bool, error) {
			if plan == "plans/even.md" {
				return planSet, nil
			}
			return nil, nil
		},
	}))
	dir := t.TempDir()
	tctx := tools.ToolContext{
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}}, ActiveRootID: "r1"},
		Identity: tools.InvocationIdentity{SessionID: "sess-scale"},
	}

	var seen []string
	cursor := ""
	pages := 0
	for {
		args := map[string]any{}
		if cursor != "" {
			args["cursor"] = cursor
		}
		raw, err := reg.Run(t.Context(), "pack_board", args, tctx)
		testutil.FailErr(t, "pack_board page", err)
		var view api.BoardView
		testutil.FailErr(t, "decode page", json.Unmarshal([]byte(raw), &view))
		if len(view.Workers) > MaxBoardWorkersPage {
			t.Fatalf("page size = %d exceeds %d", len(view.Workers), MaxBoardWorkersPage)
		}
		for _, w := range view.Workers {
			seen = append(seen, w.Name)
		}
		pages++
		if !view.WorkersHasMore {
			break
		}
		cursor = view.WorkersNextCursor
	}
	if pages != 3 || len(seen) != 50 {
		t.Fatalf("pages=%d seen=%d, want 3 and 50", pages, len(seen))
	}

	raw, err := reg.Run(t.Context(), "pack_board", map[string]any{"plan": "plans/even.md"}, tctx)
	testutil.FailErr(t, "pack_board filtered page 1", err)
	var filtered api.BoardView
	testutil.FailErr(t, "decode filtered", json.Unmarshal([]byte(raw), &filtered))
	if len(filtered.Workers) != 20 || !filtered.WorkersHasMore || filtered.WorkersOmitted != 5 || filtered.WorkersNextCursor != "20" {
		t.Fatalf("filtered page 1 = len:%d more:%v omitted:%d next:%q", len(filtered.Workers), filtered.WorkersHasMore, filtered.WorkersOmitted, filtered.WorkersNextCursor)
	}

	for _, bad := range []any{"-1", "abc", 12} {
		if _, err := reg.Run(t.Context(), "pack_board", map[string]any{"cursor": bad}, tctx); err == nil {
			t.Fatalf("cursor %v expected rejection", bad)
		}
	}
}

func TestPackBoardToolCarriesChangedSummaryNotChangedPaths(t *testing.T) {
	entries := make([]workercompletion.ChangedEntry, 0, 3574)
	entries = append(entries, workercompletion.ChangedEntry{Path: ".build", Kind: workercompletion.ChangedEntryKindDirectory})
	allPaths := make([]string, 0, 3573)
	for i := range 3565 {
		p := fmt.Sprintf(".build/arm64-apple-macosx/debug/Obj%04d.o", i)
		entries = append(entries, workercompletion.ChangedEntry{Path: p, Kind: workercompletion.ChangedEntryKindFile})
		allPaths = append(allPaths, p)
	}
	inScope := []string{
		"Sources/App/Main.swift", "Sources/App/Router.swift",
		"Sources/Core/Model.swift", "Sources/Core/Store.swift",
		"Sources/Core/Sync.swift", "Sources/Core/View.swift",
		"Tests/AppTests/RouterTests.swift", "Package.swift",
	}
	for _, p := range inScope {
		entries = append(entries, workercompletion.ChangedEntry{Path: p, Kind: workercompletion.ChangedEntryKindFile})
		allPaths = append(allPaths, p)
	}
	storedSummary, err := workercompletion.SummarizeChangedEntries(entries, []string{"Sources", "Tests", "Package.swift"})
	testutil.FailErr(t, "summarize", err)

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register board tools", RegisterBoardTools(reg, ToolDeps{
		Builder: &SnapshotBuilder{
			Tasks: workertest.NewTasks(t, 10, testdbseed.DefaultProjectID),
			Repo:  repotest.NewProvider(t),
			NamedWorkers: func(_ context.Context, _ string) ([]api.BoardWorker, error) {
				return []api.BoardWorker{{
					Name: "builder", AgentType: "implementer", State: api.WorkerStateDelivered,
					LatestJobID: "job-3574", ResultHandle: "r-builder", ResultDisposition: api.WorkerResultOpen,
					ChangedPaths: allPaths[:6], ChangedOmitted: len(allPaths) - 6,
				}}, nil
			},
		},
		OverlayMergePlan: func(_ context.Context, _ string, _ []api.WorkerTask) (*api.OverlayMergePlan, error) {
			return &api.OverlayMergePlan{
				PendingCount:    1,
				PromoteSequence: []string{"r-builder"},
				Entries: []api.OverlayMergePlanEntry{{
					OverlayID:    "r-builder",
					Worker:       "builder",
					AgentType:    "implementer",
					ChangedPaths: allPaths,
				}},
			}, nil
		},
		ChangedSummary: func(jobID string) (*api.ChangedPathSummary, bool) {
			if jobID == "job-3574" {
				return storedSummary.Clone(), true
			}
			return nil, false
		},
	}))

	dir := t.TempDir()
	raw, err := reg.Run(t.Context(), "pack_board", map[string]any{"detail_level": "full"}, tools.ToolContext{
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}}, ActiveRootID: "r1"},
		Identity: tools.InvocationIdentity{SessionID: "sess-board"},
	})
	testutil.FailErr(t, "pack_board run", err)

	var decoded struct {
		Workers []map[string]any `json:"workers"`
		Plan    struct {
			Entries []map[string]any `json:"entries"`
		} `json:"overlay_merge_plan"`
		Board string `json:"board"`
	}
	testutil.FailErr(t, "decode pack_board output", json.Unmarshal([]byte(raw), &decoded))
	if len(decoded.Workers) != 1 {
		t.Fatalf("workers = %d, want 1", len(decoded.Workers))
	}
	if _, leaked := decoded.Workers[0]["changed_paths"]; leaked {
		t.Fatalf("pack_board worker leaked changed_paths: %v", decoded.Workers[0])
	}
	if decoded.Workers[0]["changed"] == nil {
		t.Fatalf("pack_board worker missing changed summary: %v", decoded.Workers[0])
	}
	if len(decoded.Plan.Entries) != 1 {
		t.Fatalf("plan entries = %d, want 1", len(decoded.Plan.Entries))
	}
	if _, leaked := decoded.Plan.Entries[0]["changed_paths"]; leaked {
		t.Fatalf("pack_board merge plan entry leaked changed_paths: %v", decoded.Plan.Entries[0])
	}
	if decoded.Plan.Entries[0]["changed"] == nil {
		t.Fatalf("pack_board merge plan entry missing changed summary: %v", decoded.Plan.Entries[0])
	}
	// Verify overall pack_board JSON stays tiny compared to 3,574 raw paths (~180 KB).
	if len(raw) > 16384 {
		t.Fatalf("pack_board output = %d bytes, expected bounded output <= 16384", len(raw))
	}
}

func TestPackBoardToolBoundsMergePlanPathsAndUsesResultIdentity(t *testing.T) {
	longPaths := make([]string, 200)
	sharedRows := make([]api.OverlayMergeSharedPath, 200)
	for i := range longPaths {
		p := fmt.Sprintf("long/%s/file_%03d.go", strings.Repeat("s", 160), i)
		longPaths[i] = p
		sharedRows[i] = api.OverlayMergeSharedPath{Path: p, OverlayIDs: []string{"r-old", "r-other"}}
	}
	newerSummary, err := workercompletion.SummarizeChangedEntries([]workercompletion.ChangedEntry{
		{Path: "newer_round/file.go", Kind: workercompletion.ChangedEntryKindFile},
	}, nil)
	testutil.FailErr(t, "summarize newer round", err)

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register board tools", RegisterBoardTools(reg, ToolDeps{
		Builder: &SnapshotBuilder{
			Tasks: workertest.NewTasks(t, 10, testdbseed.DefaultProjectID),
			Repo:  repotest.NewProvider(t),
			NamedWorkers: func(_ context.Context, _ string) ([]api.BoardWorker, error) {
				return []api.BoardWorker{{
					Name: "builder", AgentType: "implementer", State: api.WorkerStateDelivered,
					LatestJobID: "job-newer", ResultHandle: "r-newer", ResultDisposition: api.WorkerResultOpen,
				}}, nil
			},
		},
		PromotePaths: func(_ string) []api.WorkerPromoteJobPathStatus {
			return []api.WorkerPromoteJobPathStatus{{
				WorkerID: "job-old",
				Paths:    []api.WorkerPromotePathStatus{{Path: longPaths[0], Status: api.WorkerPromotePathOutcomeClean}},
			}}
		},
		OverlayMergePlan: func(_ context.Context, _ string, _ []api.WorkerTask) (*api.OverlayMergePlan, error) {
			return &api.OverlayMergePlan{
				PendingCount:    1,
				PromoteSequence: []string{"r-old"},
				SharedPaths:     sharedRows,
				Entries: []api.OverlayMergePlanEntry{{
					OverlayID:     "r-old",
					Worker:        "builder", // same worker name as newer round, different overlay handle!
					AgentType:     "implementer",
					ChangedPaths:  longPaths,
					CleanPaths:    longPaths,
					ConflictPaths: longPaths,
				}},
			}, nil
		},
		ChangedSummary: func(jobID string) (*api.ChangedPathSummary, bool) {
			if jobID == "job-newer" {
				return newerSummary.Clone(), true
			}
			if jobID == "r-old" {
				entries := make([]workercompletion.ChangedEntry, 0, len(longPaths))
				for _, p := range longPaths {
					entries = append(entries, workercompletion.ChangedEntry{Path: p, Kind: workercompletion.ChangedEntryKindFile})
				}
				s, err := workercompletion.SummarizeChangedEntries(entries, nil)
				testutil.FailErr(t, "summarize older round", err)
				return &s, true
			}
			return nil, false
		},
	}))

	dir := t.TempDir()
	raw, err := reg.Run(t.Context(), "pack_board", map[string]any{"detail_level": "compact"}, tools.ToolContext{
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}}, ActiveRootID: "r1"},
		Identity: tools.InvocationIdentity{SessionID: "sess-plan"},
	})
	testutil.FailErr(t, "pack_board run", err)

	var decoded struct {
		PromotePaths any `json:"promote_paths"`
		Plan         struct {
			SharedPaths        []api.OverlayMergeSharedPath `json:"shared_paths"`
			SharedPathsOmitted int                          `json:"shared_paths_omitted"`
			Entries            []struct {
				OverlayID            string                  `json:"overlay_id"`
				Changed              *api.ChangedPathSummary `json:"changed"`
				CleanPaths           []string                `json:"clean_paths"`
				CleanPathsOmitted    int                     `json:"clean_paths_omitted"`
				ConflictPaths        []string                `json:"conflict_paths"`
				ConflictPathsOmitted int                     `json:"conflict_paths_omitted"`
			} `json:"entries"`
		} `json:"overlay_merge_plan"`
	}
	testutil.FailErr(t, "decode pack_board", json.Unmarshal([]byte(raw), &decoded))
	if decoded.PromotePaths != nil {
		t.Fatalf("pack_board leaked promote_paths: %v", decoded.PromotePaths)
	}
	if len(decoded.Plan.SharedPaths)+decoded.Plan.SharedPathsOmitted != 200 || len(decoded.Plan.SharedPaths) > workercompletion.MaxChangedPathSample {
		t.Fatalf("shared paths not bounded properly: len=%d omitted=%d", len(decoded.Plan.SharedPaths), decoded.Plan.SharedPathsOmitted)
	}
	if len(decoded.Plan.Entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(decoded.Plan.Entries))
	}
	e := decoded.Plan.Entries[0]
	// Must NOT attach newer round's summary ("newer_round/file.go") to older overlay "r-old"!
	if e.Changed == nil || e.Changed.Files != 200 {
		t.Fatalf("older overlay got wrong summary (possibly attached newer round by worker name): %+v", e.Changed)
	}
	if len(e.CleanPaths)+e.CleanPathsOmitted != 200 || len(e.CleanPaths) > workercompletion.MaxChangedPathSample {
		t.Fatalf("clean_paths not bounded: len=%d omitted=%d", len(e.CleanPaths), e.CleanPathsOmitted)
	}
	if len(e.ConflictPaths)+e.ConflictPathsOmitted != 200 || len(e.ConflictPaths) > workercompletion.MaxChangedPathSample {
		t.Fatalf("conflict_paths not bounded: len=%d omitted=%d", len(e.ConflictPaths), e.ConflictPathsOmitted)
	}
	// Verify overall pack_board JSON stays strictly bounded despite 200*4 long paths (~140 KB raw).
	if len(raw) > 24576 {
		t.Fatalf("pack_board output = %d bytes, expected bounded output <= 24576", len(raw))
	}
}

func TestPackBoardToolForensicBoundsLargeChangeReportAndNestedPaths(t *testing.T) {
	const sentinelPath = ".build/arm64-apple-macosx/debug/SENTINEL_BEYOND_SAMPLE_3500.o"
	rawPaths := make([]string, 0, 3574)
	diffStats := make([]api.WorkerDiffStat, 0, 100)
	for i := range 3566 {
		p := fmt.Sprintf(".build/arm64-apple-macosx/debug/Obj%04d.o", i)
		if i == 3500 {
			p = sentinelPath
		}
		rawPaths = append(rawPaths, p)
		if i < 100 {
			diffStats = append(diffStats, api.WorkerDiffStat{Path: p, Insertions: 1, Deletions: 0})
		}
	}
	inScope := []string{
		"Sources/App/Main.swift", "Sources/App/Router.swift",
		"Sources/Core/Model.swift", "Sources/Core/Store.swift",
		"Sources/Core/Sync.swift", "Sources/Core/View.swift",
		"Tests/AppTests/RouterTests.swift", "Package.swift",
	}
	rawPaths = append(rawPaths, inScope...)

	dir := t.TempDir()
	q, qReads := workertest.NewQueue(t, 10, testdbseed.DefaultProjectID, "sess-forensic")
	task := api.WorkerTask{
		ID:              "job-forensic-3574",
		ProjectID:       testdbseed.DefaultProjectID,
		WorkspacePath:   dir,
		ParentSessionID: "sess-forensic",
		WorkerName:      "swift-builder",
		AgentType:       "implementer",
		Status:          api.WorkerStatusPending,
		MergeStatus:     api.WorkerMergeStatusPending,
		Prompt:          "Implement router updates",
		Brief:           "Implement router updates",
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: append([]string{"Sources", "Tests", "Package.swift"}, rawPaths[:60]...)},
		Files:           rawPaths[:60],
		TouchedPaths:    rawPaths[:60],
		Result: &api.WorkerResult{
			Status:  "open",
			Summary: "Implemented router updates.",
			CompletionReport: &api.WorkerCompletionReport{
				LegStatus:     "complete",
				Brief:         "Implemented router updates.",
				FilesModified: rawPaths[:60],
			},
			ChangeReport: &api.WorkerChangeReport{
				ChangedPaths: rawPaths,
				Changed: func() *api.ChangedPathSummary {
					entries := make([]workercompletion.ChangedEntry, 0, len(rawPaths))
					for _, p := range rawPaths {
						entries = append(entries, workercompletion.ChangedEntry{Path: p, Kind: workercompletion.ChangedEntryKindFile})
					}
					s, err := workercompletion.SummarizeChangedEntries(entries, nil)
					testutil.FailErr(t, "summarize", err)
					return &s
				}(),
				WorkspaceDirty: true,
				MutationTools:  []string{"edit"},
				ReceiptCount:   4,
				DiffStat:       diffStats,
			},
		},
	}
	_, err := q.Enqueue(t.Context(), task)
	testutil.FailErr(t, "enqueue forensic task", err)
	claimed, err := q.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test-runner"})
	testutil.FailErr(t, "claim forensic task", err)
	_, err = q.Complete(t.Context(), claimed, *task.Result)
	testutil.FailErr(t, "complete forensic task", err)

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register board tools", RegisterBoardTools(reg, ToolDeps{
		Builder: &SnapshotBuilder{
			Tasks: qReads,
			Repo:  repotest.NewProvider(t),
		},
	}))

	raw, err := reg.Run(t.Context(), "pack_board", map[string]any{"detail_level": "forensic"}, tools.ToolContext{
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}}, ActiveRootID: "r1"},
		Identity: tools.InvocationIdentity{SessionID: "sess-forensic"},
	})
	testutil.FailErr(t, "pack_board forensic", err)

	if strings.Contains(raw, sentinelPath) {
		t.Fatalf("forensic pack_board leaked sentinel path %q beyond sample", sentinelPath)
	}
	if len(raw) > 24576 {
		t.Fatalf("forensic pack_board output = %d bytes, expected strictly bounded <= 24576", len(raw))
	}

	var decoded struct {
		Board           string `json:"board"`
		ForensicWorkers struct {
			Notice string `json:"notice"`
			Tasks  []struct {
				ID                  string   `json:"id"`
				WorkerName          string   `json:"worker_name"`
				AgentType           string   `json:"agent_type"`
				Status              string   `json:"status"`
				Files               []string `json:"files"`
				FilesOmitted        int      `json:"files_omitted"`
				TouchedPaths        []string `json:"touched_paths"`
				TouchedPathsOmitted int      `json:"touched_paths_omitted"`
				Scope               struct {
					Mode         string   `json:"mode"`
					Paths        []string `json:"paths"`
					PathsOmitted int      `json:"paths_omitted"`
				} `json:"scope"`
				Result struct {
					CompletionReport struct {
						FilesModified        []string `json:"files_modified"`
						FilesModifiedOmitted int      `json:"files_modified_omitted"`
					} `json:"completion_report"`
					ChangeReport map[string]any `json:"change_report"`
				} `json:"result"`
			} `json:"tasks"`
		} `json:"forensic_workers"`
	}
	testutil.FailErr(t, "decode forensic pack_board", json.Unmarshal([]byte(raw), &decoded))
	if strings.Contains(decoded.Board, sentinelPath) {
		t.Fatalf("forensic board text leaked sentinel path")
	}
	if len(decoded.ForensicWorkers.Tasks) != 1 {
		t.Fatalf("forensic tasks = %d, want 1", len(decoded.ForensicWorkers.Tasks))
	}
	ft := decoded.ForensicWorkers.Tasks[0]
	if ft.ID != task.ID || ft.AgentType != "implementer" || ft.Status != "complete" {
		t.Fatalf("forensic metadata not preserved: id=%q agent=%q status=%q", ft.ID, ft.AgentType, ft.Status)
	}
	if _, leaked := ft.Result.ChangeReport["changed_paths"]; leaked {
		t.Fatalf("forensic change_report leaked changed_paths")
	}
	if ft.Result.ChangeReport["changed"] == nil {
		t.Fatalf("forensic change_report missing changed summary")
	}
	if ft.Result.ChangeReport["workspace_dirty"] != true || ft.Result.ChangeReport["receipt_count"] != float64(4) {
		t.Fatalf("forensic change_report metadata missing: %+v", ft.Result.ChangeReport)
	}
	if len(ft.Result.CompletionReport.FilesModified)+ft.Result.CompletionReport.FilesModifiedOmitted != 60 {
		t.Fatalf("forensic files_modified not bounded with exact omitted: len=%d omitted=%d", len(ft.Result.CompletionReport.FilesModified), ft.Result.CompletionReport.FilesModifiedOmitted)
	}
	if len(ft.Files)+ft.FilesOmitted != 60 || len(ft.Scope.Paths)+ft.Scope.PathsOmitted != 63 {
		t.Fatalf("forensic files/scope.paths not bounded: files=%d+%d scope=%d+%d", len(ft.Files), ft.FilesOmitted, len(ft.Scope.Paths), ft.Scope.PathsOmitted)
	}
}

func TestPackBoardToolReturnsBoardWithOverlayPlanUnavailableOnReadError(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register board tools", RegisterBoardTools(reg, ToolDeps{
		Builder: &SnapshotBuilder{
			Tasks: workertest.NewTasks(t, 10, testdbseed.DefaultProjectID),
			Repo:  repotest.NewProvider(t),
			NamedWorkers: func(_ context.Context, _ string) ([]api.BoardWorker, error) {
				return []api.BoardWorker{{
					Name: "builder", AgentType: "implementer", State: api.WorkerStateDelivered,
					LatestJobID: "job-1",
				}}, nil
			},
		},
		OverlayMergePlan: func(context.Context, string, []api.WorkerTask) (*api.OverlayMergePlan, error) {
			return nil, errors.New("round store unreadable")
		},
	}))

	dir := t.TempDir()
	raw, err := reg.Run(t.Context(), "pack_board", map[string]any{"detail_level": "compact"}, tools.ToolContext{
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}}, ActiveRootID: "r1"},
		Identity: tools.InvocationIdentity{SessionID: "sess-unread"},
	})
	testutil.FailErr(t, "pack_board must return board even when overlay merge plan fails", err)

	var decoded struct {
		Board            string `json:"board"`
		OverlayMergePlan any    `json:"overlay_merge_plan"`
		Workers          []struct {
			Name string `json:"name"`
		} `json:"workers"`
	}
	testutil.FailErr(t, "decode pack_board", json.Unmarshal([]byte(raw), &decoded))
	if decoded.OverlayMergePlan != nil {
		t.Fatalf("expected omitted overlay_merge_plan on error, got %v", decoded.OverlayMergePlan)
	}
	if len(decoded.Workers) != 1 || decoded.Workers[0].Name != "builder" {
		t.Fatalf("expected rest of board workers preserved, got %+v", decoded.Workers)
	}
	if !strings.Contains(decoded.Board, "Overlay plan: unavailable") {
		t.Fatalf("board text missing 'Overlay plan: unavailable': %q", decoded.Board)
	}
}
