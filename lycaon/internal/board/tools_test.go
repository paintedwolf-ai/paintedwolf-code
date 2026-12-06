package board

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testdbseed"
	repotest "github.com/lycaon/lycaon/internal/testsetup/repoinfo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPackBoardToolReturnsSnapshot(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	builder := &SnapshotBuilder{
		Workers: workertest.NewQueue(t, 10, testdbseed.DefaultProjectID),
		Repo:    repotest.NewProvider(t),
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

func TestPackBoardToolFiltersWorkersByPlan(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	builder := &SnapshotBuilder{
		Workers: workertest.NewQueue(t, 10, testdbseed.DefaultProjectID),
		Repo:    repotest.NewProvider(t),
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
		if rej == nil || rej.Code != "TOOL_ARGS_INVALID" || rej.Data["argument_schema_tool"] != "pack_board" {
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
			Workers:      workertest.NewQueue(t, 10, testdbseed.DefaultProjectID),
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
	storedSummary := workercompletion.SummarizeChangedEntries(entries, []string{"Sources", "Tests", "Package.swift"})

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register board tools", RegisterBoardTools(reg, ToolDeps{
		Builder: &SnapshotBuilder{
			Workers: workertest.NewQueue(t, 10, testdbseed.DefaultProjectID),
			Repo:    repotest.NewProvider(t),
			NamedWorkers: func(_ context.Context, _ string) ([]api.BoardWorker, error) {
				return []api.BoardWorker{{
					Name: "builder", AgentType: "implementer", State: api.WorkerStateDelivered,
					LatestJobID: "job-3574", ResultHandle: "r-builder", ResultDisposition: api.WorkerResultOpen,
					ChangedPaths: allPaths[:6], ChangedOmitted: len(allPaths) - 6,
				}}, nil
			},
		},
		OverlayMergePlan: func(_ context.Context, _ string, _ []api.WorkerTask) *api.OverlayMergePlan {
			return &api.OverlayMergePlan{
				PendingCount:    1,
				PromoteSequence: []string{"r-builder"},
				Entries: []api.OverlayMergePlanEntry{{
					OverlayID:    "r-builder",
					Worker:       "builder",
					AgentType:    "implementer",
					ChangedPaths: allPaths,
				}},
			}
		},
		ChangedSummary: func(jobID string) (*workercompletion.ChangedPathSummary, bool) {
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
