package compaction_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTrimOverlayPromoteChunkPreservesRealProjectOverlayToolResult(t *testing.T) {
	overlaps := make([]string, worker.MaxOverlayHandleList+3)
	for i := range overlaps {
		overlaps[i] = fmt.Sprintf("ov-dep-%02d", i)
	}
	mergeResult := api.WorkerMergeResult{
		JobID:             "job-real-1",
		ResultHandle:      "ov-real-handle",
		Mode:              "preview",
		Status:            api.WorkerMergeStatusPending,
		SpillHostDir:      t.TempDir(),
		OverlapOverlayIDs: overlaps,
		PathStatus: []api.WorkerPromotePathStatus{
			{Path: "clean.go", Status: api.WorkerPromotePathOutcomeClean},
			{Path: "router.go", Status: api.WorkerPromotePathOutcomeConflict, ConflictTier: "structural", HunkCount: 3},
			{Path: "blocked.go", Status: api.WorkerPromotePathOutcome("out_of_scope")},
		},
		ConflictDigest: []api.WorkerPromoteConflictDigest{{
			Path:         "router.go",
			ConflictTier: "structural",
			Summary:      []string{"L10-12: primary: old | branch: new"},
			BranchDelta:  "+ new router branch line\n- old primary line",
		}},
	}

	projected, err := worker.ProjectOverlayToolResult(mergeResult)
	testutil.FailErr(t, "ProjectOverlayToolResult failed", err)
	if projected.ResultHandle != "ov-real-handle" {
		t.Fatalf("projected result_handle = %q, want ov-real-handle", projected.ResultHandle)
	}
	if projected.OverlapOverlayIDsOmitted != 3 {
		t.Fatalf("projected overlap_overlay_ids_omitted = %d, want 3", projected.OverlapOverlayIDsOmitted)
	}
	if len(projected.NotClean) == 0 {
		t.Fatal("expected projected not_clean entries")
	}

	raw, err := json.Marshal(projected)
	testutil.FailErr(t, "marshal projected OverlayToolResult", err)
	banners := "\n>>> overlay promote spill\nCode: " + compaction.OverlayPromoteSpillCode
	payload := string(raw) + banners

	if !compaction.IsOverlayPromoteConflictProtected(payload, nil) {
		t.Fatal("real ProjectOverlayToolResult with conflicts must be conflict-protected")
	}

	trimmed, ok := compaction.TrimOverlayPromoteChunkToBudget(payload, 0)
	if !ok {
		t.Fatal("TrimOverlayPromoteChunkToBudget returned ok=false for real ProjectOverlayToolResult")
	}
	if strings.Contains(trimmed, "L10-12") {
		t.Fatalf("conflict digest summary must be dropped: %q", trimmed)
	}
	if !strings.Contains(trimmed, compaction.OverlayPromoteSpillCode) {
		t.Fatalf("guidance banners must be preserved: %q", trimmed)
	}

	_, jsonPart, _, ok := hostmarker.SplitToolJSONBody(trimmed)
	if !ok {
		t.Fatalf("trimmed output missing JSON body: %q", trimmed)
	}
	var decoded tooloutput.OverlayToolResult
	testutil.FailErr(t, "unmarshal trimmed OverlayToolResult", json.Unmarshal([]byte(jsonPart), &decoded))

	if decoded.ResultHandle != projected.ResultHandle {
		t.Errorf("result_handle = %q, want %q", decoded.ResultHandle, projected.ResultHandle)
	}
	if decoded.Status != projected.Status {
		t.Errorf("merge_status = %q, want %q", decoded.Status, projected.Status)
	}
	if decoded.SpillPath != projected.SpillPath || decoded.SpillPath == "" {
		t.Errorf("spill_path = %q, want %q", decoded.SpillPath, projected.SpillPath)
	}
	if decoded.OverlapOverlayIDsOmitted != projected.OverlapOverlayIDsOmitted {
		t.Errorf("overlap_overlay_ids_omitted = %d, want %d", decoded.OverlapOverlayIDsOmitted, projected.OverlapOverlayIDsOmitted)
	}
	if len(decoded.NotClean) != len(projected.NotClean) {
		t.Fatalf("not_clean len = %d, want %d (%+v)", len(decoded.NotClean), len(projected.NotClean), decoded.NotClean)
	}
	if decoded.StatusCounts[api.WorkerPromotePathOutcomeConflict] != projected.StatusCounts[api.WorkerPromotePathOutcomeConflict] ||
		decoded.StatusCounts[api.WorkerPromotePathOutcomeClean] != projected.StatusCounts[api.WorkerPromotePathOutcomeClean] {
		t.Errorf("status_counts = %+v, want %+v", decoded.StatusCounts, projected.StatusCounts)
	}
	if len(decoded.FileStatusCounts) != len(projected.FileStatusCounts) {
		t.Errorf("file_status_counts = %+v, want %+v", decoded.FileStatusCounts, projected.FileStatusCounts)
	}
	if len(decoded.ConflictDigest) != 1 || !strings.Contains(decoded.ConflictDigest[0].BranchDelta, "new router branch line") {
		t.Errorf("conflict_digest = %+v, want preserved branch_delta", decoded.ConflictDigest)
	}
}
