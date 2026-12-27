package worker

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWholeResultOrderSurvivesFirstSave(t *testing.T) {
	for _, tc := range []struct{ name, selected, before, sibling string }{
		{"sibling noop", "worker", "other", "current"},
		{"unshared conflict", "worker", "current", ""},
		{"selected noop", "current", "current", "other"},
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
			if len(after.Conflicts) != 1 || after.Conflicts[0].Path != "y" || !slices.Contains(after.CleanPaths, "x") {
				t.Fatalf("after save: clean %v, conflicts %+v", after.CleanPaths, after.Conflicts)
			}
			if before.PromoteOrder != api.WorkerPromoteOrderSequential || len(before.PromoteAfter)+len(before.BlockedBy) != 0 {
				t.Fatalf("order %q after %v before %v did not resolve y", before.PromoteOrder, before.PromoteAfter, before.BlockedBy)
			}
		})
	}
}

type missingPublication struct{ MergeSessionLister }

func (l missingPublication) ListPendingOverlayPromote(ctx context.Context, sessionID string) ([]api.WorkerTask, error) {
	tasks, err := l.MergeSessionLister.ListPendingOverlayPromote(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return append(tasks, api.WorkerTask{ID: "unavailable", ParentSessionID: sessionID}), nil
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
			if id == "sibling" {
				f.merge.Sessions = missingPublication{f.svcs.Tasks}
			}
			out, err := f.merge.PreviewForSession(ctx, f.parent, "chosen", "summary", nil)
			testutil.FailErr(t, "preview with partial evidence", err)
			tool, err := ProjectOverlayToolResult(out)
			testutil.FailErr(t, "project preview", err)
			gap := tool.SiblingsUnread
			if gap == nil || gap.ListUnread || (id == "broken" && gap.More != 1) || (id == "sibling" && (!slices.Equal(gap.Results, []string{"missing"}) || !slices.Equal(tool.OverlapOverlayIDs, []string{"a"}))) {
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
			plan := overlayplan.Build(f.parent, tasks, func(sessionID, jobID string) (overlayplan.PreviewSnapshot, bool) {
				order, after, blocked, clean, conflicts, ok := cache.OverlayPreviewSnapshot(sessionID, jobID)
				if jobID == "chosen" {
					check("cache", order, after, blocked)
				}
				return overlayplan.PreviewSnapshot{PromoteOrder: order, PromoteAfter: after, BlockedBy: blocked, CleanPaths: clean, ConflictPaths: conflicts}, ok
			}, map[string]overlayplan.LatestResult{"chosen": {Handle: "z"}, id: {Handle: "a"}})
			if len(plan.Entries) != 2 || !slices.Equal(plan.PromoteSequence, []string{"a", "z"}) {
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
