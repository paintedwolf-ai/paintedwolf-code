package evidence_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/evidence/evidencetest"
	"github.com/lycaon/lycaon/internal/hostmarker"
)

func TestDecodeEscapedExcerpt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		in     string
		want   string
		wantOK bool
	}{
		{"plain", "return err", "", false},
		{"newline", `func f() {\n    return err`, "func f() {\n    return err", true},
		{"tab", `a\tb`, "a\tb", true},
		{"newline and tab", `line1\n\tline2`, "line1\n\tline2", true},
		{"other escape untouched", `fmt.Println(\"hi\")`, "", false},
		{"mixed with other escape", `fmt.Println(\"hi\")\nreturn nil`, "fmt.Println(\\\"hi\\\")\nreturn nil", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := evidence.DecodeEscapedExcerpt(tc.in)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("DecodeEscapedExcerpt(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestEscapedExcerptVerification(t *testing.T) {
	const (
		path = "pkg/service.go"
		line = 10
	)
	lines := []string{
		"func run() error {",
		"\treturn fmt.Errorf(\"failed\\nretry\")",
		"}",
		"// trailing comment 1",
		"// trailing comment 2",
		"// trailing comment 3",
	}
	records := map[string]evidence.Record{
		"source_delivery": evidencetest.NumberedDelivery(t, "read#1", path, line, lines...),
		"numbered_read": {
			Handle:     "read#1",
			Kind:       "read",
			Shape:      evidence.ShapeFileRegion,
			Path:       path,
			LineRanges: []evidence.LineRange{{Start: line, End: line + len(lines) - 1}},
			Body:       []string{hostmarker.FormatNumberedLines(lines, line)},
		},
	}

	cases := []struct {
		name        string
		citeLine    int
		excerpt     string
		wantGround  bool
		wantExcerpt string
		wantLine    int
	}{
		{
			name:        "real newline and tab",
			citeLine:    line,
			excerpt:     "func run() error {\n\treturn fmt.Errorf(\"failed\\nretry\")",
			wantGround:  true,
			wantExcerpt: "func run() error {\n\treturn fmt.Errorf(\"failed\\nretry\")",
			wantLine:    line,
		},
		{
			name:        "escaped newline and tab",
			citeLine:    line,
			excerpt:     `func run() error {\n\treturn fmt.Errorf("failed\nretry")`,
			wantGround:  false, // second \n inside literal string decodes to newline, which does not match source
			wantExcerpt: `func run() error {\n\treturn fmt.Errorf("failed\nretry")`,
			wantLine:    line,
		},
		{
			name:        "escaped newline and tab matching source",
			citeLine:    line,
			excerpt:     `func run() error {\n\treturn fmt.Errorf`,
			wantGround:  true,
			wantExcerpt: "func run() error {\n\treturn fmt.Errorf",
			wantLine:    line,
		},
		{
			name:        "literal backslash-n in source matches as written",
			citeLine:    line + 1,
			excerpt:     `return fmt.Errorf("failed\nretry")`,
			wantGround:  true,
			wantExcerpt: `return fmt.Errorf("failed\nretry")`,
			wantLine:    line + 1,
		},
		{
			name:        "escaped newline reanchors to unique line",
			citeLine:    line + 5,
			excerpt:     `func run() error {\n\treturn fmt.Errorf`,
			wantGround:  true,
			wantExcerpt: "func run() error {\n\treturn fmt.Errorf",
			wantLine:    line,
		},
		{
			name:        "shortened ellipsis stays refused",
			citeLine:    line,
			excerpt:     `func run() ... return fmt.Errorf`,
			wantGround:  false,
			wantExcerpt: `func run() ... return fmt.Errorf`,
			wantLine:    line,
		},
		{
			name:        "non-matching escaped quote stays refused",
			citeLine:    line,
			excerpt:     `func run() error {\n\treturn nil`,
			wantGround:  false,
			wantExcerpt: `func run() error {\n\treturn nil`,
			wantLine:    line,
		},
	}

	for recName, rec := range records {
		ev := evidence.AssembleLedger([]evidence.Record{rec})
		for _, tc := range cases {
			for _, mode := range []string{"explicit_handle", "path_only"} {
				t.Run(recName+"/"+mode+"/"+tc.name, func(t *testing.T) {
					var res evidence.Resolution
					triple := evidence.Triple{Path: path, Line: tc.citeLine, Excerpt: tc.excerpt}
					if mode == "explicit_handle" {
						res = evidence.ResolveObservation(evidence.CitationRoots{}, ev, "read#1", triple)
					} else {
						res = evidence.Resolve(evidence.CitationRoots{}, triple, ev, "")
					}
					if res.Verdict.Grounded() != tc.wantGround {
						t.Fatalf("grounded = %v (verdict=%s reason=%s), want %v", res.Verdict.Grounded(), res.Verdict, res.Reason, tc.wantGround)
					}
					if tc.wantGround {
						if res.Line != tc.wantLine {
							t.Fatalf("line = %d, want %d", res.Line, tc.wantLine)
						}
						if res.Excerpt != tc.wantExcerpt {
							t.Fatalf("excerpt = %q, want %q", res.Excerpt, tc.wantExcerpt)
						}
					}
				})
			}
		}
	}
}
