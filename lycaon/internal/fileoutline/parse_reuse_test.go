package fileoutline_test

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
)

func boolPtr(v bool) *bool { return &v }

type parseReuseFixture struct {
	name             string
	filename         string
	src              string
	wantParses       *bool
	wantSingleParse  bool
	wantZeroParses   bool
	wantMinSymbols   int
	wantDiagNonEmpty bool
}

func parseReuseFixtures() []parseReuseFixture {
	return []parseReuseFixture{
		{
			name:            "go_clean",
			filename:        "reuse_go_clean.go",
			src:             "package sample\n\ntype Engine struct{}\n\nfunc (e *Engine) Run(x int) int {\n\treturn x + 1\n}\n",
			wantParses:      boolPtr(true),
			wantSingleParse: true,
			wantMinSymbols:  2,
		},
		{
			name:             "go_broken",
			filename:         "reuse_go_broken.go",
			src:              "package sample\n\nfunc Broken(x int {\n\treturn x\n}\n",
			wantParses:       boolPtr(false),
			wantSingleParse:  true,
			wantDiagNonEmpty: true,
		},
		{
			name:            "python_clean",
			filename:        "reuse_py_clean.py",
			src:             "class Worker:\n    def execute(self, n):\n        return n * 2\n\ndef helper():\n    return 1\n",
			wantParses:      boolPtr(true),
			wantSingleParse: true,
			wantMinSymbols:  2,
		},
		{
			name:             "python_broken_structural_try",
			filename:         "reuse_py_broken.py",
			src:              "def broken_try():\n    try:\n        x = 1\n",
			wantParses:       boolPtr(false),
			wantSingleParse:  true,
			wantMinSymbols:   1,
			wantDiagNonEmpty: true,
		},
		{
			name:            "typescript_clean",
			filename:        "reuse_ts_clean.ts",
			src:             "export interface Runner { run(): void }\nexport function start(r: Runner): void { r.run(); }\n",
			wantParses:      boolPtr(true),
			wantSingleParse: true,
			wantMinSymbols:  2,
		},
		{
			name:             "javascript_broken",
			filename:         "reuse_js_broken.js",
			src:              "function brokenAlpha() {\n  run();\n\nfunction beta() { return 1; }\n",
			wantParses:       boolPtr(false),
			wantSingleParse:  true,
			wantMinSymbols:   1,
			wantDiagNonEmpty: true,
		},
		{
			name:            "rust_clean",
			filename:        "reuse_rs_clean.rs",
			src:             "pub struct Point { pub x: i32, pub y: i32 }\npub fn norm(p: &Point) -> i32 { p.x + p.y }\n",
			wantParses:      boolPtr(true),
			wantSingleParse: true,
			wantMinSymbols:  2,
		},
		{
			name:             "rust_broken",
			filename:         "reuse_rs_broken.rs",
			src:              "pub fn broken_rust(x: i32 -> i32 {\n    x + 1\n}\n",
			wantParses:       boolPtr(false),
			wantSingleParse:  true,
			wantDiagNonEmpty: true,
		},
		{
			name:            "css_plain_clean",
			filename:        "reuse_css_plain.css",
			src:             ".panel {\n  display: flex;\n}\n#title {\n  color: black;\n}\n",
			wantParses:      boolPtr(true),
			wantSingleParse: true,
			wantMinSymbols:  2,
		},
		{
			name:             "css_leading_markup",
			filename:         "reuse_css_markup.css",
			src:              "<style>\n.panel { display: block; }\n</style>\n",
			wantParses:       boolPtr(false),
			wantSingleParse:  true,
			wantDiagNonEmpty: true,
		},
		{
			name:       "css_modern_layer_normalized",
			filename:   "reuse_css_modern.css",
			src:        "@layer base.reset {\n  .panel { margin: 0; }\n}\n",
			wantParses: boolPtr(true),
		},
		{
			name:       "dockerfile_no_trailing_newline",
			filename:   "Dockerfile",
			src:        "FROM alpine:3.20\nRUN echo hello",
			wantParses: boolPtr(true),
		},
		{
			name:       "html_ampersand_text_fault_repaired",
			filename:   "reuse_html_amp.html",
			src:        "<!DOCTYPE html>\n<html><body><h1>Tom & Jerry</h1></body></html>\n",
			wantParses: boolPtr(true),
		},
		{
			name:           "markdown_headings",
			filename:       "reuse_doc.md",
			src:            "# Overview\n\n## Details\n\nBody text.\n",
			wantParses:     nil,
			wantZeroParses: true,
			wantMinSymbols: 2,
		},
		{
			name:           "unknown_extension",
			filename:       "reuse_notes.qqq",
			src:            "just plain notes line 1\njust plain notes line 2\n",
			wantParses:     nil,
			wantZeroParses: true,
		},
	}
}

// Analysis keys use the basename and content, not the parent directory.
// Keep the grammar and reference inputs identical while isolating each run.
var parseReuseRun atomic.Uint64

func TestAnalyzeTextParseReuseAndParity(t *testing.T) {
	run := parseReuseRun.Add(1)
	for _, tc := range parseReuseFixtures() {
		t.Run(tc.name, func(t *testing.T) {
			src := []byte(tc.src)
			filename := tc.filename
			if filename == "Dockerfile" {
				// Preserve the special basename and the missing final newline.
				src = fmt.Appendf(nil, "# fixture %d\n%s", run, tc.src)
			} else {
				filename = fmt.Sprintf("%d_%s", run, filename)
			}

			var parses int
			ctx := tsparse.WithParseObserver(t.Context(), func(_ *gotreesitter.Language, _ []byte) {
				parses++
			})
			got := fileoutline.AnalyzeText(ctx, filename, src)

			if tc.wantSingleParse && parses != 1 {
				t.Fatalf("tsparse.Parse count = %d, want 1 (tree reuse failed)", parses)
			}
			if tc.wantZeroParses && parses != 0 {
				t.Fatalf("tsparse.Parse count = %d, want 0", parses)
			}

			if !reflect.DeepEqual(got.Parses, tc.wantParses) {
				t.Fatalf("Parses = %v, want %v (errors=%+v, failure=%+v)", got.Parses, tc.wantParses, got.Errors, got.ParseFailure)
			}
			if len(got.Symbols) < tc.wantMinSymbols {
				t.Fatalf("len(Symbols) = %d, want >= %d (%+v)", len(got.Symbols), tc.wantMinSymbols, got.Symbols)
			}
			if tc.wantDiagNonEmpty && len(got.Errors) == 0 {
				t.Fatalf("expected syntax errors, got none")
			}

			// Verify exact parity with independent un-reused repomap + syntaxhealth calls.
			detected := filekind.Detect(t.Context(), filekind.DetectReq{Filename: filename, HeadSample: src, Mode: filekind.DepthDeep})
			refTags, refTree := repomap.TagsFromBytesWithGrammar(t.Context(), filename, src, detected.Grammar, repomap.NavigationFacts)
			if refTree != nil {
				refTree.Release()
			}
			if got.Language != refTags.Language {
				t.Fatalf("Language = %q, ref = %q", got.Language, refTags.Language)
			}
			if !reflect.DeepEqual(got.Definitions, refTags.Definitions) {
				t.Fatalf("Definitions mismatch:\ngot: %+v\nref: %+v", got.Definitions, refTags.Definitions)
			}
			if (got.ParseFailure == nil) != (refTags.Failure == nil) {
				t.Fatalf("ParseFailure mismatch: got=%+v ref=%+v", got.ParseFailure, refTags.Failure)
			}
			if refTags.Language != "" && refTags.Language != "markdown" && refTags.Failure == nil {
				refHealth := syntaxhealth.Analyze(t.Context(), refTags.Language, "", src, tsparse.Analysis)
				var wantParses *bool
				var wantErrors []fileoutline.SyntaxDiagnostic
				if refHealth.Status == syntaxhealth.StatusClean || refHealth.Status == syntaxhealth.StatusBroken {
					ok := refHealth.Status == syntaxhealth.StatusClean
					wantParses = &ok
					if len(refHealth.Diagnostics) > 0 {
						wantErrors = make([]fileoutline.SyntaxDiagnostic, 0, len(refHealth.Diagnostics))
						for _, d := range refHealth.Diagnostics {
							wantErrors = append(wantErrors, fileoutline.SyntaxDiagnostic{
								Row:      d.Row,
								Col:      d.Col,
								Snippet:  d.Snippet,
								Kind:     d.Kind,
								NodeType: d.NodeType,
							})
						}
					}
				}
				if !reflect.DeepEqual(got.Parses, wantParses) {
					t.Fatalf("Parses parity mismatch: got=%v ref=%v", got.Parses, wantParses)
				}
				if !reflect.DeepEqual(got.Errors, wantErrors) {
					t.Fatalf("Errors parity mismatch:\ngot: %#v\nref: %#v", got.Errors, wantErrors)
				}
			}
		})
	}
}

func TestAnalyzeTextParseReuseConcurrentAndCanceled(t *testing.T) {
	run := parseReuseRun.Add(1)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var parses int
			ctx := tsparse.WithParseObserver(t.Context(), func(_ *gotreesitter.Language, _ []byte) {
				parses++
			})
			src := []byte(fmt.Sprintf("package p\nfunc Worker%d() int { return %d }\n", idx, idx))
			got := fileoutline.AnalyzeText(ctx, fmt.Sprintf("concurrent_worker_%d_%d.go", run, idx), src)
			if parses != 1 {
				t.Errorf("worker %d parses = %d, want 1", idx, parses)
			}
			if got.Parses == nil || !*got.Parses {
				t.Errorf("worker %d Parses = %v, want true", idx, got.Parses)
			}
			if len(got.Symbols) != 1 || got.Symbols[0].Name != fmt.Sprintf("Worker%d", idx) {
				t.Errorf("worker %d Symbols = %+v", idx, got.Symbols)
			}
		}(i)
	}
	wg.Wait()

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	var canceledParses int
	obsCanceled := tsparse.WithParseObserver(canceledCtx, func(_ *gotreesitter.Language, _ []byte) {
		canceledParses++
	})
	canceledRes := fileoutline.AnalyzeText(obsCanceled, fmt.Sprintf("canceled_reuse_%d.go", run), []byte("package p\nfunc NeverParsed() {}\n"))
	if canceledParses != 0 {
		t.Fatalf("canceled AnalyzeText ran %d parses, want 0", canceledParses)
	}
	if canceledRes.ParseFailure == nil || canceledRes.ParseFailure.Reason != "canceled" {
		t.Fatalf("canceled AnalyzeText ParseFailure = %+v, want canceled", canceledRes.ParseFailure)
	}
}
