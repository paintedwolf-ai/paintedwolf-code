package compaction

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/evidence"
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
		{body: `{"result_handle":"h-1","mode":"preview","overlap_overlay_ids":["OVERLAY_PROMOTE_SPILL"]}`},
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
	out, ok := TrimOverlayPromoteChunkToBudget(string(raw)+banners, 0)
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
			out, ok := TrimOverlayPromoteChunkToBudget(string(raw), 0)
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

func TestCompactChunkOverlayPromoteDropsWholeEntriesWithoutCuttingJSON(t *testing.T) {
	conflicts := make([]api.WorkerPromoteConflictDigest, 0, 20)
	notClean := make([]api.WorkerPromotePathStatus, 0, 20)
	for i := range 20 {
		p := fmt.Sprintf("pkg/sub/file_%02d.go", i)
		conflicts = append(conflicts, api.WorkerPromoteConflictDigest{
			Path:         p,
			ConflictTier: "hard",
			BranchDelta:  strings.Repeat("😀", 120),
		})
		notClean = append(notClean, api.WorkerPromotePathStatus{
			Path:         p,
			Status:       api.WorkerPromotePathOutcomeConflict,
			ConflictTier: "hard",
		})
	}
	in := tooloutput.OverlayToolResult{
		ResultHandle:   "selected",
		Mode:           "promote",
		SpillPath:      "/tmp/spill.json",
		ConflictDigest: conflicts,
		NotClean:       notClean,
	}
	raw, err := json.Marshal(in)
	testutil.FailErr(t, "marshal large overlay result", err)

	cfg := DefaultCompactionConfig()
	cfg.ChunkTargetTokens = 180
	compactor := NewChunkCompactor(cfg, nil)
	chunk := ContentChunk{
		Kind: "tool_result",
		Class: MessageDietClass{
			Eligibility: DietEligibilityEligible,
			Strategy:    evidence.TranscriptDietPreserveStructure,
		},
	}
	out, _, err := compactor.CompactChunk(t.Context(), chunk, string(raw))
	testutil.FailErr(t, "compact overlay chunk", err)
	if !utf8.ValidString(out) {
		t.Fatal("compacted overlay chunk contains invalid UTF-8")
	}
	_, body, _, ok := hostmarker.SplitToolJSONBody(out)
	if !ok {
		t.Fatalf("compacted overlay chunk lost valid JSON envelope: %s", out)
	}
	var got tooloutput.OverlayToolResult
	testutil.FailErr(t, "decode compacted overlay JSON", json.Unmarshal([]byte(body), &got))
	if got.ConflictDigestOmitted == 0 && got.NotCleanOmitted == 0 {
		t.Fatalf("expected dropped entries to be counted, got %+v", got)
	}
	if len(got.ConflictDigest)+got.ConflictDigestOmitted != len(conflicts) {
		t.Fatalf("conflict_digest count mismatch: kept=%d omitted=%d want=%d", len(got.ConflictDigest), got.ConflictDigestOmitted, len(conflicts))
	}
	if len(got.NotClean)+got.NotCleanOmitted != len(notClean) {
		t.Fatalf("not_clean count mismatch: kept=%d omitted=%d want=%d", len(got.NotClean), got.NotCleanOmitted, len(notClean))
	}
}

// Every list of a promote result can be cut to the budget, and each cut entry is
// counted, so the reader knows what is missing.
func TestTrimOverlayPromoteChunkCountsEveryDroppedEntry(t *testing.T) {
	in := tooloutput.OverlayToolResult{
		ResultHandle:      "selected",
		Mode:              "promote",
		SpillPath:         "/tmp/spill.json",
		ConflictDigest:    []api.WorkerPromoteConflictDigest{{Path: "a.go", BranchDelta: "+ line"}, {Path: "b.go"}},
		ReadyResolutions:  []api.WorkerReadyResolution{{Path: "a.go"}, {Path: "b.go"}},
		NotClean:          []api.WorkerPromotePathStatus{{Path: "a.go", Status: api.WorkerPromotePathOutcomeConflict}},
		SharedCleanPaths:  []api.WorkerPromotePathStatus{{Path: "c.go"}, {Path: "d.go"}, {Path: "e.go"}},
		OverlapOverlayIDs: []string{"o1"},
		SourceEvidence:    &api.WorkerSourceEvidence{Kind: "verify", Status: "passed", EvidenceRefs: []string{"e1", "e2"}},
		Changed:           &api.ChangedPathSummary{Files: 5, Sample: []string{"a.go", "b.go"}, Omitted: 3},
		UnknownOverlap:    &api.WorkerUnknownOverlap{Workers: []string{"w1", "w2"}, WorkersOmitted: 1, UnnamedCount: 1},
	}
	raw, err := json.Marshal(in)
	testutil.FailErr(t, "marshal promote result", err)
	out, ok := TrimOverlayPromoteChunkToBudget(string(raw), 1)
	if !ok {
		t.Fatal("promote result was not trimmed")
	}
	_, body, _, ok := hostmarker.SplitToolJSONBody(out)
	if !ok {
		t.Fatalf("trimmed result has no JSON body: %s", out)
	}
	var got tooloutput.OverlayToolResult
	testutil.FailErr(t, "decode trimmed result", json.Unmarshal([]byte(body), &got))
	want := tooloutput.OverlayToolResult{
		ResultHandle:              "selected",
		Mode:                      "promote",
		SpillPath:                 "/tmp/spill.json",
		ConflictDigestOmitted:     2,
		ReadyResolutionsOmitted:   2,
		NotCleanOmitted:           1,
		SharedCleanPathsOmitted:   3,
		OverlapOverlayIDsOmitted:  1,
		SourceEvidence:            &api.WorkerSourceEvidence{Kind: "verify", Status: "passed"},
		SourceEvidenceRefsOmitted: 2,
		Changed:                   &api.ChangedPathSummary{Files: 5, Omitted: 5},
		UnknownOverlap:            &api.WorkerUnknownOverlap{WorkersOmitted: 3, UnnamedCount: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("trimmed result = %+v\nwant %+v", got, want)
	}
}
