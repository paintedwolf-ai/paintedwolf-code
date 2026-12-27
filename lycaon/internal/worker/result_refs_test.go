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
	s.nameOverlaps(t.Context(), &out)
	if !slices.Equal(out.OverlapOverlayIDs, []string{"result-1"}) {
		t.Fatalf("overlaps = %v", out.OverlapOverlayIDs)
	}
	if gap := out.SiblingsUnread; gap == nil || gap.More != 2 || gap.ListUnread || len(gap.Results) != 0 || out.PromoteOrder != api.WorkerPromoteOrderSequential || out.PathStatus[0].PromoteOrder != out.PromoteOrder || len(out.PathStatus[0].BlockedBy) != 0 {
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
	if orders["a"] != api.WorkerPromoteOrderCleanIfFirst || orders["b"] != api.WorkerPromoteOrderSequential {
		t.Fatalf("per-path evidence = %v", orders)
	}
	f.merge.Sessions = unreadPendingList{f.svcs.Tasks}
	out = preview()
	if gap := out.SiblingsUnread; gap == nil || !gap.ListUnread || gap.More != 0 || len(gap.Results) != 0 || len(out.OverlapOverlayIDs) != 0 || out.PromoteOrder != api.WorkerPromoteOrderSequential {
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
		gap := &api.WorkerSiblingsUnread{More: 2}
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
		if len(raw) > MaxOverlayResultBytes || read == nil || len(read.Results) > MaxOverlayHandleList || read.More+len(read.Results) != MaxOverlayHandleList+5 || gap.More != 2 || wire.PromoteOrder != api.WorkerPromoteOrderSequential {
			t.Fatalf("bytes=%d, original omissions=%d, order=%q", len(raw), gap.More, wire.PromoteOrder)
		}
	}
}
