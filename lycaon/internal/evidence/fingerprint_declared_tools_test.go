package evidence_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/ingestion"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Every native tool the evidence catalog declares captures something citable
// from a minimal result: a body, a path or a URL.
func TestDeclaredNativeEvidenceToolsCaptureContent(t *testing.T) {
	binding, err := evidence.LoadBinding()
	testutil.FailErr(t, "LoadBinding", err)
	args := map[string]any{
		"path": "pkg/main.go", "paths": []any{"pkg/main.go"}, "path_a": "pkg/a.go", "path_b": "pkg/b.go",
		"dest": "pkg/out.json", "url": "https://docs.example.test/page",
	}
	content := `{"path":"pkg/main.go","url":"https://docs.example.test/page","results":[{"url":"https://docs.example.test/page"}],"anchors":[{"path":"pkg/main.go","line":3,"content":"func main() {}"}],"outcome":"accepted"}`
	native := 0
	for _, tool := range binding.DeclaredToolNames() {
		if ingestion.IsMCPToolName(tool) {
			continue
		}
		native++
		t.Run(tool, func(t *testing.T) {
			rec := evidence.BuildEvidenceRecord(evidence.CitationRoots{}, tool, args, evidence.ToolOutput{Body: content})
			if rec.Kind == "" {
				t.Fatal("declared tool built no record")
			}
			if len(rec.Body) == 0 && len(evidence.IndexedPathsForRecord(rec)) == 0 && len(evidence.ObservedURLsForRecord(rec)) == 0 {
				t.Fatalf("record captured nothing citable: %+v", rec)
			}
		})
	}
	if native == 0 {
		t.Fatal("evidence catalog declares no native tools")
	}
}

// Every native tool the evidence catalog declares has a dispatch arm: its
// record states a fidelity. A declared tool that changes files records the
// path it was handed.
func TestDeclaredNativeEvidenceToolsHaveADispatchArm(t *testing.T) {
	binding, err := evidence.LoadBinding()
	testutil.FailErr(t, "LoadBinding", err)
	const path = "pkg/main.go"
	args := map[string]any{"path": path, "paths": []any{path}, "path_a": path, "path_b": path, "dest": path, "url": "https://docs.example.test/page"}
	content := `{"path":"pkg/main.go","outcome":"accepted"}`
	for _, tool := range binding.DeclaredToolNames() {
		if ingestion.IsMCPToolName(tool) {
			continue
		}
		rec := evidence.BuildEvidenceRecord(evidence.CitationRoots{}, tool, args, evidence.ToolOutput{Body: content})
		if rec.Kind == "" {
			continue
		}
		if rec.Fidelity == "" {
			t.Errorf("%s: declared tool has no dispatch arm", tool)
		}
		if toolcontract.ChangesFiles(tool) && !slices.Contains(evidence.IndexedPathsForRecord(rec), path) {
			t.Errorf("%s changes files but recorded paths %v, want %s", tool, evidence.IndexedPathsForRecord(rec), path)
		}
	}
}
