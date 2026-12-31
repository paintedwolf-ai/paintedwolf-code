package survey

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/summarize"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/testutil"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tsparse"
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

// A briefing says of each source what the outline says of it when read at once,
// and says that it was read in pieces when cut across chunks, never blaming a
// line that only the cut broke.
func TestBriefingNamesASourceReadInPart(t *testing.T) {
	for path, text := range map[string]string{
		"a.go":     "package a\n\nfunc lost(a, = b) {}\n",
		"a.sql":    "CREATE TABLE kept (y INT);\n\nCREATE TABLE (y INT);\n",
		"A.vue":    "<template><p>x</p></template>\n\n<script lang=\"coffee\">go = -> 1</script>\n",
		"whole.go": "package a\n\nfunc Kept() int {\n\tx := 1\n\ty := 2\n\treturn x + y\n}\n",
	} {
		outline, err := fileoutline.BuildContent(t.Context(), path, []byte(text), 0)
		testutil.FailErr(t, "outline", err)
		if (outline.ReadInPart() == "") != (path == "whole.go") {
			t.Errorf("%s: the outline says %q", path, outline.ReadInPart())
		}
		for _, pieces := range []bool{false, true} {
			dir := t.TempDir()
			prefix := strings.Repeat("\n", 200)
			if pieces && path == "whole.go" {
				// Place the chunk boundary inside the function body.
				prefix = strings.Repeat("\n", 170)
			}
			writeFile(t, dir, path, prefix+text)
			tool := testSummarizeTool(t, dir)
			if pieces {
				tool.Caps.Gather.FileChunkBytes = 200
			}
			resp, _, err := tool.Summarize(t.Context(), SummarizeRequest{Path: path}, nativefixture.Context(dir))
			testutil.FailErr(t, "brief", err)
			want := ""
			if pieces {
				want = summarize.ReadInPiecesNotice
			} else if outline.FaultLine > 0 {
				want = fileoutline.ReadInPart(200 + outline.FaultLine)
			}
			if len(resp.Pack.Identity) != 1 || resp.Pack.Identity[0].Partial != want {
				t.Errorf("%s, in pieces %t: %+v, want %q", path, pieces, resp.Pack.Identity, want)
			}
		}
	}
}

// Summarize shares the parser's own analysis limit instead of imposing a
// smaller chunk cut: a whole file up to the limit is read at once with no
// partial notice, and a whole file above it says it was read in pieces rather
// than naming a line broken by the cut.
func TestBriefingReadsAtOnceUpToParserLimitAndInPiecesAboveIt(t *testing.T) {
	caps := summarize.DefaultCaps()
	if caps.Gather.FileChunkBytes != tsparse.MaxAnalysisBytes || caps.Gather.FileReadBytes != tsparse.MaxAnalysisBytes {
		t.Fatalf("FileChunkBytes=%d FileReadBytes=%d, want parser limit %d", caps.Gather.FileChunkBytes, caps.Gather.FileReadBytes, tsparse.MaxAnalysisBytes)
	}
	if caps.Gather.MaxBytes < tsparse.MaxAnalysisBytes {
		t.Fatalf("MaxBytes=%d < parser limit %d", caps.Gather.MaxBytes, tsparse.MaxAnalysisBytes)
	}

	buildWholeGo := func(targetBytes int) string {
		var b strings.Builder
		b.WriteString("package big\n\n")
		pad := strings.Repeat("\t_ = 1\n", 40)
		for i := 0; b.Len() < targetBytes; i++ {
			fmt.Fprintf(&b, "func F%d() {\n%s}\n\n", i, pad)
		}
		return b.String()
	}

	t.Run("at_or_below_parser_limit", func(t *testing.T) {
		dir := t.TempDir()
		body := buildWholeGo((1 << 20) + 128*1024)
		if len(body) <= 1<<20 || len(body) > tsparse.MaxAnalysisBytes {
			t.Fatalf("fixture size = %d, want between 1 MiB and %d", len(body), tsparse.MaxAnalysisBytes)
		}
		writeFile(t, dir, "whole.go", body)
		tool := testSummarizeTool(t, dir)
		resp, _, err := tool.Summarize(t.Context(), SummarizeRequest{Path: "whole.go"}, nativefixture.Context(dir))
		testutil.FailErr(t, "summarize whole file above 1 MiB", err)
		if len(resp.Pack.Identity) != 1 || resp.Pack.Identity[0].Partial != "" {
			t.Fatalf("whole file below parser limit marked partial: %+v", resp.Pack.Identity)
		}
	})

	t.Run("above_parser_limit", func(t *testing.T) {
		dir := t.TempDir()
		body := buildWholeGo(tsparse.MaxAnalysisBytes + 64*1024)
		writeFile(t, dir, "huge.go", body)
		tool := testSummarizeTool(t, dir)
		resp, _, err := tool.Summarize(t.Context(), SummarizeRequest{Path: "huge.go"}, nativefixture.Context(dir))
		testutil.FailErr(t, "summarize whole file above parser limit", err)
		if len(resp.Pack.Identity) != 1 || resp.Pack.Identity[0].Partial != summarize.ReadInPiecesNotice {
			t.Fatalf("above parser limit identity = %+v, want %q", resp.Pack.Identity, summarize.ReadInPiecesNotice)
		}
		if strings.Contains(resp.Pack.Identity[0].Partial, "line ") {
			t.Fatalf("cut-only partial named a line: %q", resp.Pack.Identity[0].Partial)
		}
	})

	t.Run("read_budget_cut_never_names_a_line", func(t *testing.T) {
		dir := t.TempDir()
		body := buildWholeGo(4096)
		writeFile(t, dir, "cut.go", body)
		tool := testSummarizeTool(t, dir)
		tool.Caps.Gather.FileReadBytes = 512
		resp, _, err := tool.Summarize(t.Context(), SummarizeRequest{Path: "cut.go"}, nativefixture.Context(dir))
		testutil.FailErr(t, "summarize read-budget-cut file", err)
		if len(resp.Pack.Identity) != 1 || resp.Pack.Identity[0].Partial != summarize.ReadInPiecesNotice {
			t.Fatalf("read-budget-cut identity = %+v, want %q", resp.Pack.Identity, summarize.ReadInPiecesNotice)
		}
	})
}
