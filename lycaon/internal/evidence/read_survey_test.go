package evidence_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReadEvidenceSurvey_expressedScopeNonSurvey(t *testing.T) {
	args := map[string]any{"path": "pkg/a.go", "offset": 1, "limit": 2}
	content := `{"path":"pkg/a.go","mode":"content","content":"1| package main\n","offset":1,"limit":2,"total_lines":10,"truncated":true}`
	if evidence.ReadEvidenceSurvey(args, content) {
		t.Fatal("expressed-scope read should not be survey")
	}
}

func TestReadEvidenceSurvey_unboundedOutlineSurvey(t *testing.T) {
	args := map[string]any{"path": "pkg/a.go"}
	content := `{"path":"pkg/a.go","mode":"outline","symbols":[{"kind":"func","name":"main","line":1}],"total_lines":500,"truncated":false,"selected":0,"total":1}`
	if !evidence.ReadEvidenceSurvey(args, content) {
		t.Fatal("unbounded outline read should be survey")
	}
}

func TestReadEvidenceSurvey_escalatedLiteralNonSurvey(t *testing.T) {
	args := map[string]any{"path": "pkg/a.go"}
	content := `{"path":"pkg/a.go","mode":"content","content":"1| package main\n","offset":1,"limit":500,"total_lines":500,"truncated":false}`
	if evidence.ReadEvidenceSurvey(args, content) {
		t.Fatal("escalated literal full read should not be survey")
	}
}

func TestReadHighlightRecords_mintsFromHighlights(t *testing.T) {
	content := `{"mode":"outline","highlights":[{"path":"src/a.go","line":10,"content":"10| func entry() {}"}]}`
	recs := evidence.ReadHighlightRecords(evidence.CitationRoots{}, content)
	if len(recs) != 1 {
		t.Fatalf("records = %d want 1", len(recs))
	}
	if recs[0].Survey {
		t.Fatal("highlight records must not be survey-grade")
	}
	if recs[0].LineRanges[0].Start != 10 {
		t.Fatalf("line = %d want 10", recs[0].LineRanges[0].Start)
	}
}

func TestPatchReadHighlightHandles_patchesJSON(t *testing.T) {
	in := `{"highlights":[{"path":"a.go","line":1,"content":"x"}]}`
	out, err := evidence.PatchReadHighlightHandles(in, []string{"read#2"})
	testutil.FailErr(t, "evidence.PatchReadHighlightHandles failed", err)
	if out == in {
		t.Fatal("expected patched handles")
	}
	if !strings.Contains(out, `"handle":"read#2"`) {
		t.Fatalf("out = %q", out)
	}
}

func TestPatchReadHighlightHandles_preservesHostBanner(t *testing.T) {
	banner := "\n>>> Tool feedback\nCode: DOOM_LOOP_REPEAT_WARN"
	in := `{"mode":"outline","highlights":[{"path":"src/a.go","line":10,"content":"10| func entry() {}"}]}` + banner
	out, err := evidence.PatchReadHighlightHandles(in, []string{"read#1"})
	testutil.FailErr(t, "evidence.PatchReadHighlightHandles failed", err)
	if !strings.Contains(out, `"handle":"read#1"`) {
		t.Fatalf("missing handle: %q", out)
	}
	if !strings.Contains(out, "Code: DOOM_LOOP_REPEAT_WARN") {
		t.Fatalf("host banner must survive evidence patch: %q", out)
	}
}

func TestExtractEmbeddedHandlesRequiresAuthenticatedParentEnvelope(t *testing.T) {
	if got := evidence.ExtractEmbeddedHandles(`{"anchors":[{"handle":"summarize#1"}]}`); len(got) != 0 {
		t.Fatalf("bare JSON extracted handles: %v", got)
	}
	if got := evidence.ExtractEmbeddedHandles("[summarize#2]\n{\"anchors\":[{\"handle\":\"read#1\"}]}"); len(got) != 0 {
		t.Fatalf("cross-kind handle extracted: %v", got)
	}
	if got := evidence.ExtractEmbeddedHandles("[summarize#2]\n{\"anchors\":[{\"handle\":\"summarize#3\"}]}"); len(got) != 0 {
		t.Fatalf("out-of-range child ordinal extracted: %v", got)
	}
	if got := evidence.ExtractEmbeddedHandles("[summarize#2]\n{\"anchors\":[{\"handle\":\"summarize#1\"}]}", "summarize#9"); len(got) != 0 {
		t.Fatalf("unlisted parent handle extracted children: %v", got)
	}
	gotSummarize := evidence.ExtractEmbeddedHandles("[summarize#3]\n{\"anchors\":[{\"handle\":\"summarize#1\"},{\"handle\":\"summarize#2\"}]}", "summarize#3")
	if len(gotSummarize) != 2 || gotSummarize[0] != "summarize#1" || gotSummarize[1] != "summarize#2" {
		t.Fatalf("summarize children = %v", gotSummarize)
	}
	gotRead := evidence.ExtractEmbeddedHandles("[read#1]\n{\"highlights\":[{\"handle\":\"read#2\"}]}", "read#1")
	if len(gotRead) != 1 || gotRead[0] != "read#2" {
		t.Fatalf("read highlight children = %v", gotRead)
	}
	gotPage := evidence.ExtractEmbeddedHandles("[page#2]\n{\"frames\":[{\"evidence_handle\":\"page#1\"}]}", "page#2")
	if len(gotPage) != 1 || gotPage[0] != "page#1" {
		t.Fatalf("page frame children = %v", gotPage)
	}
}
