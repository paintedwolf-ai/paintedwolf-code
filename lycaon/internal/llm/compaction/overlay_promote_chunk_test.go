package compaction

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

// Protection follows the raised spill code and the payload's structure; text
// in the output that names the code decides nothing.
func TestIsOverlayPromoteConflictProtected(t *testing.T) {
	payloads := []struct {
		body       string
		structural bool
	}{
		{body: `{"result_handle":"h-1","mode":"preview","conflict_digest":[{"path":"a.go","summary":["L1-2"]}]}`, structural: true},
		{body: `{"result_handle":"h-1","mode":"preview","conflict_digest":[{"path":"a.go","summary":["literal } brace"]}]}`, structural: true},
		{body: `{"result_handle":"h-1","mode":"preview","not_clean":[{"path":"a.go","status":"conflict"}]}`, structural: true},
		{body: `{"result_handle":"h-1","mode":"preview","status_counts":{"clean":1}}`},
		{body: `{"result_handle":"h-1","mode":"preview","promote_after":["OVERLAY_PROMOTE_SPILL"]}`},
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
	in := tooloutput.OverlayToolResult{
		ResultHandle: "ov-1",
		Mode:         "preview",
		SpillPath:    "promote-spills/ov-1.json",
		StatusCounts: map[api.WorkerPromotePathOutcome]int{
			api.WorkerPromotePathOutcomeClean:    1,
			api.WorkerPromotePathOutcomeConflict: 1,
		},
		NotClean: []api.WorkerPromotePathStatus{
			{Path: "router.go", Status: api.WorkerPromotePathOutcomeConflict, HunkCount: 4},
		},
		NotCleanOmitted: 2,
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
	if strings.Contains(out, "L10-12") {
		t.Fatalf("digest summary lines must be dropped: %q", out[:200])
	}
	if !strings.Contains(out, "branch line") {
		t.Fatalf("branch_delta must be preserved in %q", out)
	}
	if !strings.Contains(out, "promote-spills/ov-1.json") {
		t.Fatalf("missing spill_path in %q", out)
	}
	if !strings.Contains(out, `"result_handle":"ov-1"`) {
		t.Fatalf("missing result_handle in %q", out)
	}
	if !strings.Contains(out, `"not_clean_omitted":2`) {
		t.Fatalf("missing not_clean_omitted in %q", out)
	}
	if !strings.Contains(out, "router.go") {
		t.Fatalf("missing not_clean path in %q", out)
	}
	if !strings.Contains(out, "OVERLAY_PROMOTE_SPILL") {
		t.Fatalf("guidance banners must be preserved: %q", out[len(out)-120:])
	}
}

func TestTrimOverlayPromoteChunkPreservesSiblingReadStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		unread *api.WorkerUnknownOverlap
	}{
		{"all read", nil},
		{"list unavailable", &api.WorkerUnknownOverlap{ListUnread: true}},
		{"results unavailable", &api.WorkerUnknownOverlap{Workers: []string{"first", "second"}, WorkersOmitted: 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := tooloutput.OverlayToolResult{
				ResultHandle:   "selected",
				Mode:           "preview",
				UnknownOverlap: tc.unread,
				ConflictDigest: []api.WorkerPromoteConflictDigest{{
					Path:        "router.go",
					BranchDelta: strings.Repeat("x", 2*overlayPromoteChunkBranchDeltaMax),
				}},
			}
			raw, err := json.Marshal(in)
			testutil.FailErr(t, "marshal overlay preview", err)
			out, ok := TrimOverlayPromoteChunk(string(raw))
			if !ok || len(out) >= len(raw) {
				t.Fatalf("expected shorter preview, got %d bytes from %d", len(out), len(raw))
			}
			_, body, _, ok := hostmarker.SplitToolJSONBody(out)
			if !ok {
				t.Fatal("shortened preview has no JSON body")
			}
			var got tooloutput.OverlayToolResult
			testutil.FailErr(t, "decode shortened preview", json.Unmarshal([]byte(body), &got))
			if !reflect.DeepEqual(got.UnknownOverlap, tc.unread) {
				t.Errorf("sibling read status = %+v, want %+v", got.UnknownOverlap, tc.unread)
			}
		})
	}
}

func TestOverlayPromoteChunkMinimalIsolatesSiblingReadStatus(t *testing.T) {
	in := tooloutput.OverlayToolResult{
		UnknownOverlap: &api.WorkerUnknownOverlap{Workers: []string{"pending"}, WorkersOmitted: 1},
	}
	got := overlayPromoteChunkMinimal(in)
	if !reflect.DeepEqual(got.UnknownOverlap, in.UnknownOverlap) {
		t.Fatalf("sibling read status = %+v, want %+v", got.UnknownOverlap, in.UnknownOverlap)
	}
	got.UnknownOverlap.WorkersOmitted++
	got.UnknownOverlap.Workers[0] = "changed"
	if in.UnknownOverlap.WorkersOmitted != 1 || in.UnknownOverlap.Workers[0] != "pending" {
		t.Fatalf("changing shortened result changed original sibling status: %+v", in.UnknownOverlap)
	}
}
