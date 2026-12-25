package survey

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/summarize"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/testutil"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func TestSummarizeErrorKind(t *testing.T) {
	if got := summarizeErrorKind(nil); got != "" {
		t.Fatalf("no diags → %q want empty", got)
	}
	missing := []fileoutline.SyntaxDiagnostic{{Kind: syntaxhealth.DiagnosticMissing}}
	if got := summarizeErrorKind(missing); got != summarize.ErrorKindIncomplete {
		t.Fatalf("missing-only → %q want %q", got, summarize.ErrorKindIncomplete)
	}
	mixed := []fileoutline.SyntaxDiagnostic{{Kind: syntaxhealth.DiagnosticMissing}, {Kind: syntaxhealth.DiagnosticError}}
	if got := summarizeErrorKind(mixed); got != summarize.ErrorKindUnexpected {
		t.Fatalf("any ERROR → %q want %q", got, summarize.ErrorKindUnexpected)
	}
}

func TestBuildSummarizeResponseSurfacesFeedbackFields(t *testing.T) {
	res := summarize.Result{
		Task: "t",
		Pack: summarize.ContextPack{
			Identity: []summarize.PackIdentity{{
				Path: "a.tsx", Kind: "file", ParseHealth: "no_symbols",
				ErrorKind: summarize.ErrorKindUnexpected,
			}},
		},
		Anchors: []summarize.Anchor{
			{Path: "a.go", Line: 2, Excerpt: "func A"},
			{Path: "a.go", Line: 6, Excerpt: "helper"},
		},
		Orchestration: summarize.OrchestrationReport{
			Curator: summarize.CuratorStats{PrimaryLimitReason: "pack_budget"},
		},
	}
	resp := buildSummarizeResponse(res)

	if len(resp.Anchors) != 2 {
		t.Fatalf("anchors = %d want 2", len(resp.Anchors))
	}
	if resp.Anchors[0].Rank != 1 {
		t.Fatalf("anchor[0] rank = %d", resp.Anchors[0].Rank)
	}
	if resp.Anchors[1].Rank != 2 {
		t.Fatalf("anchor[1] rank = %d", resp.Anchors[1].Rank)
	}
	raw, err := json.Marshal(resp)
	testutil.FailErr(t, "encode briefing", err)
	for _, diagnostic := range []string{"parse_health", "errors", "parses", "error_kind"} {
		if strings.Contains(string(raw), "\""+diagnostic+"\"") {
			t.Fatalf("parser diagnostic leaked: %s", raw)
		}
	}
}

// A briefing says of each source what the outline says of it, also when the
// source is read in pieces.
func TestBriefingNamesASourceReadInPart(t *testing.T) {
	for path, text := range map[string]string{
		"a.go":     "package a\n\nfunc lost(a, = b) {}\n",
		"a.sql":    "CREATE TABLE kept (y INT);\n\nCREATE TABLE (y INT);\n",
		"A.vue":    "<template><p>x</p></template>\n\n<script lang=\"coffee\">go = -> 1</script>\n",
		"whole.go": "package a\n\nfunc Kept() {}\n",
	} {
		outline, err := fileoutline.BuildContent(t.Context(), path, []byte(text), 0)
		testutil.FailErr(t, "outline", err)
		if (outline.ReadInPart() == "") != (path == "whole.go") {
			t.Errorf("%s: the outline says %q", path, outline.ReadInPart())
		}
		for _, pieces := range []bool{false, true} {
			dir := t.TempDir()
			writeFile(t, dir, path, strings.Repeat("\n", 200)+text)
			tool := testSummarizeTool(t, dir)
			if pieces {
				tool.Caps.Gather.FileChunkBytes = 200
			}
			resp, _, err := tool.Summarize(t.Context(), SummarizeRequest{Path: path}, nativefixture.Context(dir))
			testutil.FailErr(t, "brief", err)
			want := ""
			if outline.FaultLine > 0 {
				want = fileoutline.ReadInPart(200 + outline.FaultLine)
			}
			if len(resp.Pack.Identity) != 1 || resp.Pack.Identity[0].Partial != want {
				t.Errorf("%s, in pieces %t: %+v, want %q", path, pieces, resp.Pack.Identity, want)
			}
		}
	}
}
