package compaction

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Protection follows the raised spill code and the payload's structure; text
// in the output that names the code decides nothing.
func TestIsOverlayPromoteConflictProtected(t *testing.T) {
	payloads := []struct {
		body       string
		structural bool
	}{
		{body: `{"job_id":"job-1","conflict_digest":[{"path":"a.go","summary":["L1-2"]}]}`, structural: true},
		{body: `{"job_id":"job-1","conflict_digest":[{"path":"a.go","summary":["literal } brace"]}]}`, structural: true},
		{body: `{"job_id":"job-1","clean_paths":["a.go"]}`},
		{body: `{"job_id":"job-1","clean_paths":["OVERLAY_PROMOTE_SPILL"]}`},
		{body: "not json OVERLAY_PROMOTE_SPILL"},
	}
	for _, payload := range payloads {
		for _, codes := range [][]string{nil, {"OTHER"}, {OverlayPromoteSpillCode}} {
			want := payload.structural || slices.Contains(codes, OverlayPromoteSpillCode)
			if got := IsOverlayPromoteConflictProtected(payload.body, codes); got != want {
				t.Errorf("payload %s, codes %v: protected %v, want %v", payload.body, codes, got, want)
			}
		}
	}
}

func TestTrimOverlayPromoteChunkDropsDigestSummariesKeepsSpill(t *testing.T) {
	in := api.WorkerMergeResult{
		JobID:          "job-1",
		Mode:           "preview",
		SpillPath:      "promote-spills/job-1.json",
		CleanPaths:     []string{"util.go"},
		UnknownOverlap: &api.WorkerUnknownOverlap{Workers: []string{"editor"}, UnnamedCount: 1, WorkersOmitted: 2},
		PathStatus: []api.WorkerPromotePathStatus{
			{Path: "util.go", Status: api.WorkerPromotePathOutcomeClean},
			{Path: "router.go", Status: api.WorkerPromotePathOutcomeConflict, HunkCount: 4},
		},
		ConflictDigest: []api.WorkerPromoteConflictDigest{{
			Path:        "router.go",
			Summary:     []string{"L10-12: primary: p | branch: b", "L20-22: primary: x | branch: y"},
			BranchDelta: "+ branch line\n- primary line",
		}},
	}
	raw, err := json.Marshal(in)
	testutil.FailErr(t, "json.Marshal failed", err)
	banners := "\n>>> overlay promote spill\nCode: OVERLAY_PROMOTE_SPILL"
	out, ok := TrimOverlayPromoteChunk(string(raw) + banners)
	if !ok {
		t.Fatal("expected compact")
	}
	var trimmed api.WorkerMergeResult
	testutil.FailErr(t, "decode trimmed result", json.NewDecoder(strings.NewReader(strings.TrimPrefix(out, overlayPromoteChunkPreservePrefix))).Decode(&trimmed))
	if u := trimmed.UnknownOverlap; u == nil || u.UnnamedCount != 1 || u.WorkersOmitted != 2 || len(u.Workers) != 1 || u.Workers[0] != "editor" {
		t.Fatalf("trimmed overlap %+v", u)
	}
	if strings.Contains(out, "L10-12") {
		t.Fatalf("digest summary lines must be dropped: %q", out[:200])
	}
	if !strings.Contains(out, "branch line") {
		t.Fatalf("branch_delta must be preserved in %q", out)
	}
	if !strings.Contains(out, "promote-spills/job-1.json") {
		t.Fatalf("missing spill_path in %q", out)
	}
	if !strings.Contains(out, "util.go") || !strings.Contains(out, "router.go") {
		t.Fatalf("missing path_status paths in %q", out)
	}
	if !strings.Contains(out, "OVERLAY_PROMOTE_SPILL") {
		t.Fatalf("guidance banners must be preserved: %q", out[len(out)-120:])
	}
}
