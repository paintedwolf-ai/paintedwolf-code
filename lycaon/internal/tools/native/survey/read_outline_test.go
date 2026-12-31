package survey

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/logoutline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The outline's declared kind alone selects the response form: every kind,
// with each payload set or unset, renders that kind's form or is refused when
// the kind's own payload is missing.
func TestOutlineResponseFollowsDeclaredKind(t *testing.T) {
	digest := &logoutline.Digest{Format: logoutline.FormatLogfmt, RecordCount: 5, ParsedCount: 5}
	symbols := []fileoutline.Symbol{{Kind: "function", Name: "main", Line: 3}}
	kinds := append(api.AllOutlineKindValues(), api.OutlineKind("unknown"))
	for _, kind := range kinds {
		for _, withDigest := range []bool{false, true} {
			for _, withSymbols := range []bool{false, true} {
				outline := fileoutline.Result{Kind: kind, Path: "f", TotalLines: 5, Source: "tree_sitter"}
				if withDigest {
					outline.LogDigest = digest
				}
				if withSymbols {
					outline.Symbols = symbols
				}
				resp, err := OutlineResponse("f", outline)
				switch {
				case kind == api.OutlineKindSymbols:
					if err != nil || resp.OutlineKind != kind || resp.LogDigest != nil || resp.Symbols == nil {
						t.Fatalf("kind %s digest=%v symbols=%v: resp=%+v err=%v", kind, withDigest, withSymbols, resp, err)
					}
				case kind == api.OutlineKindLogDigest && withDigest:
					if err != nil || resp.OutlineKind != kind || resp.LogDigest != digest || resp.Symbols != nil {
						t.Fatalf("kind %s symbols=%v: resp=%+v err=%v", kind, withSymbols, resp, err)
					}
				default:
					if err == nil {
						t.Fatalf("kind %q digest=%v symbols=%v: want refusal", kind, withDigest, withSymbols)
					}
				}
			}
		}
	}
}

// The answer names the line from which on symbols can be missing, also for a
// language without a syntax report and for a script that nobody can read.
func TestOutlineNamesAFileReadInPart(t *testing.T) {
	for path, text := range map[string]string{
		"a.go":     "package a\n\nfunc lost(a, = b) {}\n",
		"a.tsx":    "function kept() {}\n\nfunction lost(a, = b) {}\n",
		"a.sql":    "CREATE TABLE kept (y INT);\n\nCREATE TABLE (y INT);\n",
		"A.vue":    "<template><p>x</p></template>\n\n<script lang=\"coffee\">go = -> 1</script>\n",
		"whole.go": "package a\n",
	} {
		outline, err := fileoutline.BuildContent(t.Context(), path, []byte(text), 0)
		testutil.FailErr(t, "outline", err)
		got, err := OutlineResponse(path, outline)
		testutil.FailErr(t, "answer", err)
		want := 3
		if path == "whole.go" {
			want = 0
		}
		if got.UnreadFromLine != want || !strings.Contains(got.TruncationBanner, outline.ReadInPart()) {
			t.Errorf("%s: unread from line %d, want %d: %s", path, got.UnreadFromLine, want, got.TruncationBanner)
		}
	}
}
