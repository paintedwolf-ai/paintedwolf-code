package search

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerManifestRowsBounds(t *testing.T) {
	t.Parallel()

	// Negative: nil WorkerSummary or already-grounded WorkerSummary returns nil without allocating rows.
	if rows := workerManifestRows("p1", "s1", api.Message{ID: "m1"}, "2026-01-01T00:00:00Z", "assistant"); rows != nil {
		t.Fatalf("nil summary rows = %+v, want nil", rows)
	}
	grounded := api.Message{
		ID:            "m2",
		Content:       "Modified: src/a.go",
		WorkerSummary: &api.WorkerSummaryMeta{Status: api.WorkerSummaryStatusComplete, Grounding: &api.CitationGrounding{}},
	}
	if rows := workerManifestRows("p1", "s1", grounded, "2026-01-01T00:00:00Z", "assistant"); rows != nil {
		t.Fatalf("grounded summary rows = %+v, want nil", rows)
	}

	// Negative: ungrounded summary with non-manifest text emits only the single
	// fallback summary row (no spurious path rows).
	empty := api.Message{
		ID:            "m3",
		Content:       "no manifest paths here",
		WorkerSummary: &api.WorkerSummaryMeta{Status: api.WorkerSummaryStatusComplete},
	}
	fallbackRows := workerManifestRows("p1", "s1", empty, "2026-01-01T00:00:00Z", "assistant")
	if len(fallbackRows) != 1 || fallbackRows[0].Path != "" || fallbackRows[0].Kind != "worker_manifest" {
		t.Fatalf("fallback manifest rows = %+v, want single pathless worker_manifest row", fallbackRows)
	}

	// Positive control: valid ungrounded manifest content emits bounded worker_manifest IndexRows.
	valid := api.Message{
		ID:            "m4",
		Content:       "Files:\n- `lycaon/internal/search/project_lifecycle.go`\n",
		WorkerSummary: &api.WorkerSummaryMeta{Status: api.WorkerSummaryStatusComplete},
	}
	rows := workerManifestRows("p1", "s1", valid, "2026-01-01T00:00:00Z", "assistant")
	if len(rows) == 0 {
		t.Fatal("expected at least one worker_manifest row for valid manifest content")
	}
	if rows[0].Kind != "worker_manifest" || rows[0].ProjectID != "p1" || rows[0].SessionID != "s1" {
		t.Fatalf("unexpected row: %+v", rows[0])
	}
}
