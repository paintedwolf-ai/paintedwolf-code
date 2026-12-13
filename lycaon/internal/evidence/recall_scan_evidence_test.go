package evidence_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
)

func TestRecallScanViewsClassifyAsScanEvidenceAndGenericRecallNeverDoes(t *testing.T) {
	b := evidence.ActiveBinding()

	for _, view := range []string{"scan.list", "scan.summary", "scan.findings", "scan.compare"} {
		args := map[string]any{"record": map[string]any{"view": view}}
		if got := b.ToolKindForArgs("recall", args); got != "scan" {
			t.Fatalf("ToolKindForArgs(recall, %s) = %q, want scan", view, got)
		}
		if got := b.TranscriptDietForToolArgs("recall", args); got != evidence.TranscriptDietSpillPointer {
			t.Fatalf("TranscriptDietForToolArgs(recall, %s) = %q, want spill_pointer", view, got)
		}
	}

	// Negative control: a generic recall query mentioning a scan id or scan tool name
	// MUST NEVER classify as scan evidence.
	for _, args := range []map[string]any{
		{"query": "scan:sec-1"},
		{"query": "scan_compare new_scan_id=sec-1"},
		{"history": map[string]any{"search": "scan_summary"}},
		{"record": map[string]any{"view": "help", "params": map[string]any{"view": "scan.summary"}}},
	} {
		if got := b.ToolKindForArgs("recall", args); got != "recall" {
			t.Fatalf("generic recall %v classified as %q, want recall (never scan)", args, got)
		}
		if got := b.TranscriptDietForToolArgs("recall", args); got != evidence.TranscriptDietShapeBounded {
			t.Fatalf("generic recall %v diet = %q, want shape_bounded", args, got)
		}
	}

	// BuildEvidenceRecord on a recall scan.compare payload produces kind=scan, shape=artifact,
	// survey=false, and indexes finding paths inside record.data.
	dir := t.TempDir()
	body := `{"record":{"view":"scan.compare","status":"ok","data":{"new_findings":[{"locations":[{"uri":"pkg/auth.go"}]}],"resolved_findings":[{"locations":[{"uri":"pkg/old.go"}]}]}}}`
	rec := evidence.BuildEvidenceRecord(dir, "recall", map[string]any{
		"record": map[string]any{"view": "scan.compare", "params": map[string]any{"new_scan_id": "scan-2"}},
	}, body)
	if rec.Kind != "scan" || rec.Shape != evidence.ShapeArtifact || rec.Survey {
		t.Fatalf("recall scan.compare record = {Kind:%q Shape:%q Survey:%v}, want {scan artifact false}", rec.Kind, rec.Shape, rec.Survey)
	}
	if !rec.HasPath("pkg/auth.go") || !rec.HasPath("pkg/old.go") {
		t.Fatalf("expected scan.compare paths indexed, got %v", evidence.IndexedPathsForRecord(rec))
	}

	// Generic recall search returning text mentioning scan-2 must remain kind=recall, survey=true.
	genericRec := evidence.BuildEvidenceRecord(dir, "recall", map[string]any{"query": "scan-2"}, `{"hits":[{"path":"pkg/auth.go","snippet":"scan-2 complete"}]}`)
	if genericRec.Kind != "recall" || !genericRec.Survey {
		t.Fatalf("generic recall record = {Kind:%q Survey:%v}, want {recall true}", genericRec.Kind, genericRec.Survey)
	}
}
