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
// exact target path(s) it was handed.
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

	// jq_edit indexes distinct dest when set, and falls back to path when dest is absent.
	jqDest := evidence.BuildEvidenceRecord(evidence.CitationRoots{}, "jq_edit", map[string]any{"path": "src/in.json", "dest": "out/dest.json"}, evidence.ToolOutput{Body: `{"ok":true}`})
	if got := evidence.IndexedPathsForRecord(jqDest); !slices.Equal(got, []string{"out/dest.json"}) {
		t.Fatalf("jq_edit with distinct dest indexed %v, want [out/dest.json]", got)
	}
	jqFallback := evidence.BuildEvidenceRecord(evidence.CitationRoots{}, "jq_edit", map[string]any{"path": "src/in.json"}, evidence.ToolOutput{Body: `{"ok":true}`})
	if got := evidence.IndexedPathsForRecord(jqFallback); !slices.Equal(got, []string{"src/in.json"}) {
		t.Fatalf("jq_edit without dest indexed %v, want [src/in.json]", got)
	}

	// code_rewrite with multiple paths and no singular path indexes the full paths set.
	rewrite := evidence.BuildEvidenceRecord(evidence.CitationRoots{}, "code_rewrite", map[string]any{"paths": []any{"pkg/a.go", "pkg/b.go", "pkg/c.go"}}, evidence.ToolOutput{Body: `{"ok":true}`})
	gotRewrite := evidence.IndexedPathsForRecord(rewrite)
	slices.Sort(gotRewrite)
	if !slices.Equal(gotRewrite, []string{"pkg/a.go", "pkg/b.go", "pkg/c.go"}) {
		t.Fatalf("code_rewrite indexed %v, want [pkg/a.go pkg/b.go pkg/c.go]", gotRewrite)
	}
}

// A Python result proves what the program printed, as it printed it, and no
// source it may have read.
func TestAPythonResultProvesWhatItPrinted(t *testing.T) {
	content := `{"execution_id":"e1","exit_code":1,"stdout":"pages: 1\ntitle: \"Yearly report\"\n","stderr":"cannot open notes/plan.md\n"}`
	rec := evidence.BuildEvidenceRecord(evidence.CitationRoots{}, toolcontract.ToolPython, map[string]any{"script": "tools/check.py"}, evidence.ToolOutput{Body: content})
	for excerpt, want := range map[string]bool{
		`title: "Yearly report"`:    true,
		"cannot open notes/plan.md": true,
		`"exit_code":1`:             true,
		"pages: 2 of the report":    false,
	} {
		if got, _ := evidence.VerifyRecord(rec, evidence.Claim{Excerpt: excerpt}); got != want {
			t.Errorf("%q proven = %v, want %v", excerpt, got, want)
		}
	}
	if paths := evidence.IndexedPathsForRecord(rec); len(paths) != 0 {
		t.Errorf("the output counts as having read %v", paths)
	}
}
