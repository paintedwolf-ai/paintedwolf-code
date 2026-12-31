package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type namer map[string]workerrecords.JobNames

func (n namer) NamesByJob(_ context.Context, jobID string) (workerrecords.JobNames, bool, error) {
	if jobID == "broken" {
		return workerrecords.JobNames{}, false, errors.New("store closed")
	}
	names, ok := n[jobID]
	return names, ok, nil
}

var names = namer{
	"job-1": {Worker: "parser-fix", Handle: "result-1"},
	"job-2": {Worker: "docs"},
}

// A refusal about a worker's job carries the worker and its result handle in
// place of the job; a job with no worker round or a failed lookup carries
// neither, and data without a job is left as it is.
func TestRefusalsNameTheJobsWorkerAndResult(t *testing.T) {
	for _, tc := range []struct {
		job  string
		want map[string]any
	}{
		{"job-1", map[string]any{"worker": "parser-fix", "overlay_id": "result-1"}},
		{"job-2", map[string]any{"worker": "docs"}},
		{"job-none", map[string]any{}},
		{"broken", map[string]any{}},
	} {
		got := withResultRef(t.Context(), names, map[string]any{"job_id": tc.job})
		if len(got) != len(tc.want) {
			t.Fatalf("%s: data = %v want %v", tc.job, got, tc.want)
		}
		for k, v := range tc.want {
			if got[k] != v {
				t.Fatalf("%s: data = %v want %v", tc.job, got, tc.want)
			}
		}
	}
	if got := withResultRef(t.Context(), names, map[string]any{"overlay_id": "x"}); len(got) != 1 {
		t.Fatalf("data without a job changed: %v", got)
	}
}

// One missing handle can affect several paths. It counts once.
func TestMergeResultNamesOverlapsByHandle(t *testing.T) {
	s := &MergeService{Names: names}
	out := api.WorkerMergeResult{
		OverlapJobIDs: []string{"job-1", "job-2", "broken"},
		BlockedBy:     []string{"broken"},
		PathStatus:    []api.WorkerPromotePathStatus{{Path: "shared", PromoteOrder: api.WorkerPromoteOrderCleanIfFirst, BlockedBy: []string{"broken"}}},
		Rebased:       []api.OverlayRebaseOutcome{{OverlayID: "job-1", Status: api.WorkerMergeStatusRebasing}},
	}
	s.recordPromoteOutput(t.Context(), "parent", "chosen", &out, wholeResult)
	if !slices.Equal(out.OverlapOverlayIDs, []string{"result-1"}) {
		t.Fatalf("overlaps = %v", out.OverlapOverlayIDs)
	}
	if gap := out.SiblingsUnread; gap == nil || gap.Omitted != 2 || gap.ListUnread || len(gap.Results) != 0 || out.PromoteOrder != api.WorkerPromoteOrderSequential || out.PathStatus[0].PromoteOrder != out.PromoteOrder || len(out.PathStatus[0].BlockedBy) != 0 {
		t.Fatalf("missing names = %+v, path advice = %+v", gap, out.PathStatus)
	}
	if len(out.Rebased) != 1 || out.Rebased[0].OverlayID != "result-1" {
		t.Fatalf("rebased children = %+v", out.Rebased)
	}
}

type unreadPendingList struct{ MergeSessionLister }

func (unreadPendingList) ListPendingOverlayPromote(context.Context, string) ([]api.WorkerTask, error) {
	return nil, errors.New("pending list unavailable")
}

func TestPromotionAdviceSeparatesMissingEvidenceFromOverlaps(t *testing.T) {
	ctx := t.Context()
	f := overlayNewSQLFixture(t, map[string][]byte{"a": []byte("original a\n"), "b": []byte("original b\n")})
	files := []string{"a", "b"}
	own := map[string][]byte{"a": []byte("worker a\n"), "b": []byte("worker b\n")}
	other := map[string][]byte{"a": []byte("sibling a\n"), "b": []byte("sibling b\n")}
	f.seedPendingWorker(t, "chosen", files, own, nil)
	f.seedPendingWorker(t, "sibling", files, other, nil)
	f.merge.Sessions = f.svcs.Tasks
	f.merge.Scans = overlayStaticScanHook{planID: "readable-result"}
	f.merge.Names = namer{"sibling": {Handle: "other-result"}}
	plan := promotionstate.New()
	f.merge.Reconcile = plan
	preview := func() api.WorkerMergeResult {
		t.Helper()
		out, err := f.merge.PreviewForSession(ctx, f.parent, "chosen", "summary", nil)
		testutil.FailErr(t, "preview selected result", err)
		order, _, _, _, _, ok := plan.OverlayPreviewSnapshot(f.parent, "chosen")
		if !ok || order != out.PromoteOrder {
			t.Fatalf("cached order = %q, preview = %q", order, out.PromoteOrder)
		}
		return out
	}
	if out := preview(); out.PromoteOrder != api.WorkerPromoteOrderCleanIfFirst || out.SiblingsUnread != nil {
		t.Fatalf("complete order = %q, gap %+v", out.PromoteOrder, out.SiblingsUnread)
	}
	rel, err := sourceblob.RelPath(contentSHA256(other["b"]))
	testutil.FailErr(t, "locate sibling body", err)
	testutil.FailErr(t, "disconnect sibling body", os.Remove(filepath.Join(f.dataDir, "source-content", rel)))
	out := preview()
	if gap := out.SiblingsUnread; gap == nil || !slices.Equal(gap.Results, []string{"other-result"}) || !slices.Equal(out.OverlapOverlayIDs, gap.Results) || out.PromoteOrder != api.WorkerPromoteOrderSequential {
		t.Fatalf("partial evidence = %+v, overlaps %v, order %q", gap, out.OverlapOverlayIDs, out.PromoteOrder)
	}
	orders := map[string]api.WorkerPromoteOrderKind{}
	for _, row := range out.PathStatus {
		orders[row.Path] = row.PromoteOrder
	}
	if orders["a"] != api.WorkerPromoteOrderSequential || orders["b"] != api.WorkerPromoteOrderSequential {
		t.Fatalf("per-path evidence = %v", orders)
	}
	f.merge.Sessions = unreadPendingList{f.svcs.Tasks}
	out = preview()
	if gap := out.SiblingsUnread; gap == nil || !gap.ListUnread || gap.Omitted != 0 || len(gap.Results) != 0 || len(out.OverlapOverlayIDs) != 0 || out.PromoteOrder != api.WorkerPromoteOrderSequential {
		t.Fatalf("unknown pending list = %+v, overlaps %v, order %q", gap, out.OverlapOverlayIDs, out.PromoteOrder)
	}
	saved, err := f.merge.PromoteOverlay(ctx, f.parent, "chosen", api.PromoteOverlayInput{})
	testutil.FailErr(t, "save with unavailable advice", err)
	if saved.Status != api.WorkerMergeStatusMerged || saved.SiblingsUnread == nil || !saved.SiblingsUnread.ListUnread {
		t.Fatalf("save = %q, gap %+v", saved.Status, saved.SiblingsUnread)
	}
	for name, want := range own {
		got, err := os.ReadFile(filepath.Join(f.primary, name))
		testutil.FailErr(t, "read saved "+name, err)
		if string(got) != string(want) {
			t.Fatalf("%s = %q", name, got)
		}
	}
}

func TestUnreadSiblingHandlesStayBoundedAndCounted(t *testing.T) {
	for _, size := range []int{32, MaxOverlayResultBytes} {
		gap := &api.WorkerSiblingsUnread{Omitted: 2}
		for i := 0; i < MaxOverlayHandleList+3; i++ {
			gap.Results = append(gap.Results, fmt.Sprintf("%d-%s", i, strings.Repeat("x", size)))
		}
		out := api.WorkerMergeResult{Mode: "preview", ResultHandle: "selected", PromoteOrder: api.WorkerPromoteOrderSequential, SiblingsUnread: gap}
		summary, err := ProjectOverlayToolResult(out)
		testutil.FailErr(t, "project gaps", err)
		raw, err := json.Marshal(summary)
		testutil.FailErr(t, "encode summary", err)
		var wire api.WorkerMergeResult
		testutil.FailErr(t, "decode summary", json.Unmarshal(raw, &wire))
		read := wire.SiblingsUnread
		if len(raw) > MaxOverlayResultBytes || read == nil || len(read.Results) > MaxOverlayHandleList || read.Omitted+len(read.Results) != MaxOverlayHandleList+5 || gap.Omitted != 2 || wire.PromoteOrder != api.WorkerPromoteOrderSequential {
			t.Fatalf("bytes=%d, original omissions=%d, order=%q", len(raw), gap.Omitted, wire.PromoteOrder)
		}
		inputSet := make(map[string]bool, len(gap.Results))
		for _, h := range gap.Results {
			inputSet[h] = true
		}
		seen := make(map[string]bool, len(read.Results))
		for _, h := range read.Results {
			if !inputSet[h] {
				t.Fatalf("retained unread handle %q not present in input", h)
			}
			if seen[h] {
				t.Fatalf("duplicate retained unread handle %q", h)
			}
			seen[h] = true
		}
	}
}

func TestMergeResultRequiresCompatiblePathOrders(t *testing.T) {
	first := PromotePathOrder{Path: "a", Order: api.WorkerPromoteOrderCleanAfter, PromoteAfter: []string{"one"}}
	for _, second := range []PromotePathOrder{
		{Path: "b", Order: api.WorkerPromoteOrderCleanAfter, PromoteAfter: []string{"two"}},
		{Path: "b", Order: api.WorkerPromoteOrderCleanIfFirst, BlockedBy: []string{"one"}},
		{Path: "b", Order: api.WorkerPromoteOrderSequential},
	} {
		for _, orders := range [][]PromotePathOrder{{first, second}, {second, first}} {
			var result api.WorkerMergeResult
			assessment := PromoteAssessment{CleanPaths: []string{"a", "b"}, PathOrders: orders, OverlapJobIDs: []string{"one"}}
			if len(second.PromoteAfter) > 0 {
				assessment.OverlapJobIDs = append(assessment.OverlapJobIDs, "two")
			}
			testutil.FailErr(t, "prepare merge result", fillMergeResult(t.Context(), &result, assessment, promoteOutputOpts{}))
			settlePromoteOrder(&result, wholeResult)
			if result.PromoteOrder != api.WorkerPromoteOrderSequential || len(result.PromoteAfter)+len(result.BlockedBy) != 0 {
				t.Fatalf("orders %+v gave %+v", orders, result)
			}
		}
	}
}

func TestWholeResultOrderSurvivesFirstSave(t *testing.T) {
	for _, tc := range []struct {
		name, selected, before, sibling string
		resolves                        bool
	}{
		{"sibling noop", "worker", "other", "current", false},
		{"unshared conflict", "worker", "current", "", false},
		{"selected noop", "current", "current", "other", false},
		{"both conflicts resolved", "worker", "current", "base", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			files := func(x, y string) map[string][]byte {
				return map[string][]byte{"x": []byte(x + "\n"), "y": []byte(y + "\n")}
			}
			f := overlayNewSQLFixture(t, files("base", "base"))
			paths := []string{"x", "y"}
			f.seedPendingWorker(t, "chosen", paths, files("worker", tc.selected), nil)
			overlayWriteFiles(t, f.primary, files("current", tc.before))
			edits := files("base", tc.sibling)
			if tc.sibling == "" {
				delete(edits, "y")
			}
			f.seedPendingWorker(t, "sibling", paths, edits, nil)
			overlayWriteFiles(t, f.primary, files("current", "current"))
			f.merge.Sessions = f.svcs.Tasks
			f.merge.Scans = overlayStaticScanHook{planID: "whole-result"}
			f.merge.Names = namer{"sibling": {Handle: "first"}, "chosen": {Handle: "second"}}
			before, err := f.merge.PreviewForSession(ctx, f.parent, "chosen", "summary", nil)
			testutil.FailErr(t, "preview both paths", err)
			proved := false
			for _, row := range before.PathStatus {
				if row.Path == "x" && row.PromoteOrder == api.WorkerPromoteOrderCleanAfter && slices.Equal(row.PromoteAfter, []string{"first"}) {
					proved = true
				}
			}
			if !proved {
				t.Fatalf("lost proven order on x: %+v", before.PathStatus)
			}
			_, err = f.merge.PreviewForSession(ctx, f.parent, "sibling", "summary", nil)
			testutil.FailErr(t, "preview sibling", err)
			saved, err := f.merge.PromoteOverlay(ctx, f.parent, "sibling", api.PromoteOverlayInput{})
			testutil.FailErr(t, "save sibling", err)
			if saved.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("sibling status = %q", saved.Status)
			}
			after, err := f.merge.PreviewForSession(ctx, f.parent, "chosen", "summary", nil)
			testutil.FailErr(t, "preview after saving sibling", err)
			if tc.resolves {
				if len(after.Conflicts) != 0 || len(after.CleanPaths) != 2 || before.PromoteOrder != api.WorkerPromoteOrderCleanAfter || !slices.Equal(before.PromoteAfter, []string{"first"}) {
					t.Fatalf("order %q after %v, clean %v, conflicts %+v", before.PromoteOrder, before.PromoteAfter, after.CleanPaths, after.Conflicts)
				}
				return
			}
			if len(after.Conflicts) != 1 || after.Conflicts[0].Path != "y" || !slices.Contains(after.CleanPaths, "x") {
				t.Fatalf("after save: clean %v, conflicts %+v", after.CleanPaths, after.Conflicts)
			}
			if before.PromoteOrder != api.WorkerPromoteOrderSequential || len(before.PromoteAfter)+len(before.BlockedBy) != 0 {
				t.Fatalf("order %q after %v before %v did not resolve y", before.PromoteOrder, before.PromoteAfter, before.BlockedBy)
			}
		})
	}
}

func TestUnreadOrderingEvidenceClearsToolCacheAndPlan(t *testing.T) {
	for _, id := range []string{"sibling", "broken"} {
		t.Run(id, func(t *testing.T) {
			ctx := t.Context()
			f := overlayNewSQLFixture(t, map[string][]byte{"file": []byte("base\n")})
			f.seedPendingWorker(t, "chosen", []string{"file"}, map[string][]byte{"file": []byte("chosen\n")}, nil)
			f.seedPendingWorker(t, id, []string{"file"}, map[string][]byte{"file": []byte("sibling\n")}, nil)
			f.merge.Sessions = f.svcs.Tasks
			f.merge.Names = namer{"sibling": {Handle: "a"}, "unavailable": {Handle: "missing"}}
			cache := promotionstate.New()
			f.merge.Reconcile = cache
			latest := map[string]overlayplan.LatestResult{"chosen": {Handle: "z", CanPromote: true}, id: {Handle: "a", CanPromote: true}}
			sequence := []string{"z"}
			if id == "sibling" {
				f.seedPendingWorker(t, "unavailable", []string{"other"}, map[string][]byte{"other": []byte("new\n")}, nil)
				missing := readBoundWorker(t, f.svcs.Queue.reads, "unavailable")
				testutil.FailErr(t, "disconnect worker capture", os.Remove(missing.WorkspaceOverlayPath))
				latest["unavailable"] = overlayplan.LatestResult{Handle: "missing", CanPromote: true}
			}
			out, err := f.merge.PreviewForSession(ctx, f.parent, "chosen", "summary", nil)
			testutil.FailErr(t, "preview with partial evidence", err)
			tool, err := ProjectOverlayToolResult(out)
			testutil.FailErr(t, "project preview", err)
			gap := tool.SiblingsUnread
			if gap == nil || gap.ListUnread || (id == "broken" && gap.Omitted != 1) || (id == "sibling" && (!slices.Equal(gap.Results, []string{"missing"}) || !slices.Equal(tool.OverlapOverlayIDs, []string{"a"}))) {
				t.Fatalf("unread %+v, overlaps %v", gap, tool.OverlapOverlayIDs)
			}
			check := func(where string, order api.WorkerPromoteOrderKind, after, blocked []string) {
				t.Helper()
				if order != api.WorkerPromoteOrderSequential || len(after)+len(blocked) != 0 {
					t.Errorf("%s: order %q after %v before %v", where, order, after, blocked)
				}
			}
			check("tool", tool.PromoteOrder, tool.PromoteAfter, tool.BlockedBy)
			board := cache.PromotePathBoardLines(f.parent)
			if len(board) != 1 || len(board[0].Paths) != 1 || len(out.PathStatus) != 1 {
				t.Fatalf("missing path status: board %+v, preview %+v", board, out.PathStatus)
			}
			for _, row := range []api.WorkerPromotePathStatus{board[0].Paths[0], out.PathStatus[0]} {
				check("path", row.PromoteOrder, row.PromoteAfter, row.BlockedBy)
			}
			tasks, err := f.svcs.Tasks.ListPendingOverlayPromote(ctx, f.parent)
			testutil.FailErr(t, "read pending tasks", err)
			plan, err := overlayplan.Build(f.parent, tasks, overlayplan.Inputs{
				Latest: latest,
				ResultFiles: func(task api.WorkerTask) (overlayplan.ResultFiles, error) {
					return f.merge.ResultFiles(ctx, &task)
				},
				Preview: func(sessionID, jobID string) (overlayplan.PreviewSnapshot, bool) {
					order, after, blocked, clean, conflicts, ok := cache.OverlayPreviewSnapshot(sessionID, jobID)
					if jobID == "chosen" {
						check("cache", order, after, blocked)
					}
					return overlayplan.PreviewSnapshot{PromoteOrder: order, PromoteAfter: after, BlockedBy: blocked, CleanPaths: clean, ConflictPaths: conflicts}, ok
				},
			})
			testutil.FailErr(t, "build overlay plan", err)
			if len(plan.Entries) != len(latest) || !slices.Equal(plan.PromoteSequence, sequence) {
				t.Fatalf("unexpected plan %+v", plan)
			}
			for _, row := range plan.Entries {
				if row.OverlayID == "z" {
					check("plan", row.PromoteOrder, row.PromoteAfter, row.BlockedBy)
				}
			}
		})
	}
}
