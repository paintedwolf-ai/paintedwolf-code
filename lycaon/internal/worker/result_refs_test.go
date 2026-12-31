package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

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

func TestMergeResultNamesChildrenByHandle(t *testing.T) {
	s := &MergeService{Names: names}
	out := api.WorkerMergeResult{
		Rebased: []api.OverlayRebaseOutcome{{OverlayID: "job-1", Status: api.WorkerMergeStatusRebasing}},
	}
	nameRebasedChildren(s, t.Context(), &out)
	if out.Rebased[0].OverlayID != "result-1" {
		t.Fatalf("rebased child = %q, want its result handle", out.Rebased[0].OverlayID)
	}
}

func TestPreviewSeparatesMissingEvidenceFromOverlaps(t *testing.T) {
	f := overlayNewSQLFixture(t, map[string][]byte{"a": []byte("base")})
	for _, job := range []string{"chosen", "peer", "unknown", "broken"} {
		f.seedPendingWorker(t, job, []string{"a"}, map[string][]byte{"a": []byte(job)}, nil)
	}
	f.merge.Names = namer{"peer": {Handle: "other"}, "unknown": {Worker: "unnamed-result"}}
	peers := overlayPendingSessionLister{merge: f.merge, queue: f.svcs.Queue, ids: []string{"peer", "unknown"}}
	for _, unread := range []bool{false, true} {
		if unread {
			peers.ids = append(peers.ids, "broken")
		}
		f.merge.Sessions = peers
		out, err := f.merge.PreviewForSession(t.Context(), f.parent, "chosen", "", nil)
		testutil.FailErr(t, "inspect peers", err)
		projection, err := ProjectOverlayToolResult(out)
		testutil.FailErr(t, "project preview", err)
		gap := projection.UnknownOverlap
		if gap == nil || gap.ListUnread != unread || gap.UnnamedCount != 0 || len(projection.OverlapGuidance) == 0 {
			t.Fatalf("missing peer evidence: %+v", projection)
		}
		if unread {
			if len(gap.Workers) != 0 || len(projection.OverlapOverlayIDs) != 0 {
				t.Fatalf("incomplete listing reported as known: %+v", projection)
			}
		} else if !slices.Equal(gap.Workers, []string{"unnamed-result"}) || !slices.Equal(projection.OverlapOverlayIDs, []string{"other"}) {
			t.Fatalf("known overlap mixed with missing handle: %+v", projection)
		}
	}
}

func TestUnreadSiblingNamesStayBoundedAndCounted(t *testing.T) {
	for _, size := range []int{32, MaxOverlayResultBytes} {
		gap := &api.WorkerUnknownOverlap{WorkersOmitted: 2, UnnamedCount: 1}
		for i := 0; i < MaxOverlayHandleList+3; i++ {
			gap.Workers = append(gap.Workers, fmt.Sprintf("%d-%s", i, strings.Repeat("x", size)))
		}
		out := api.WorkerMergeResult{Mode: "preview", ResultHandle: "selected", UnknownOverlap: gap, SpillHostDir: t.TempDir()}
		summary, err := ProjectOverlayToolResult(out)
		testutil.FailErr(t, "project gaps", err)
		raw, err := json.Marshal(summary)
		testutil.FailErr(t, "encode summary", err)
		var wire api.WorkerMergeResult
		testutil.FailErr(t, "decode summary", json.Unmarshal(raw, &wire))
		read := wire.UnknownOverlap
		if len(raw) > MaxOverlayResultBytes || read == nil || len(read.Workers) > MaxOverlayHandleList ||
			read.WorkersOmitted+len(read.Workers) != MaxOverlayHandleList+5 || read.UnnamedCount != 1 ||
			gap.WorkersOmitted != 2 || len(gap.Workers) != MaxOverlayHandleList+3 {
			t.Fatalf("bytes=%d, original omissions=%d, projected %+v", len(raw), gap.WorkersOmitted, read)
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
