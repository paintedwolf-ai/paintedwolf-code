package syntaxhealth_test

import (
	"context"
	"reflect"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

func TestAnalyzeWithTreeParityAndReuse(t *testing.T) {
	fixtures := []struct {
		name            string
		lang            string
		src             string
		wantReusedParse bool
	}{
		{
			name:            "go_clean",
			lang:            "go",
			src:             "package p\nfunc Run() int { return 1 }\n",
			wantReusedParse: true,
		},
		{
			name:            "go_broken",
			lang:            "go",
			src:             "package p\nfunc Broken( {\n}\n",
			wantReusedParse: true,
		},
		{
			name:            "python_structural_try_fault",
			lang:            "python",
			src:             "def f():\n    try:\n        x = 1\n",
			wantReusedParse: true,
		},
		{
			name:            "css_plain",
			lang:            "css",
			src:             ".box { padding: 4px; }\n",
			wantReusedParse: true,
		},
		{
			name:            "css_leading_markup",
			lang:            "css",
			src:             "<style>.box { padding: 4px; }</style>\n",
			wantReusedParse: true,
		},
		{
			name:            "css_modern_layer_falls_back",
			lang:            "css",
			src:             "@layer app.base {\n  .box { margin: 0; }\n}\n",
			wantReusedParse: false,
		},
		{
			name:            "dockerfile_no_trailing_newline_falls_back",
			lang:            "dockerfile",
			src:             "FROM alpine:3.20\nRUN echo ok",
			wantReusedParse: false,
		},
		{
			name:            "dockerfile_with_trailing_newline_reuses",
			lang:            "dockerfile",
			src:             "FROM alpine:3.20\nRUN echo ok\n",
			wantReusedParse: true,
		},
		{
			name:            "html_ampersand_repair",
			lang:            "html",
			src:             "<div>A & B</div>\n",
			wantReusedParse: false, // initial tree reused, repair parse runs once
		},
	}

	for _, tc := range fixtures {
		t.Run(tc.name, func(t *testing.T) {
			src := []byte(tc.src)
			entry := grammars.DetectLanguageByName(tc.lang)
			if entry == nil {
				t.Fatalf("missing grammar for %q", tc.lang)
			}
			tree, err := tsparse.Parse(t.Context(), entry.Language(), src, tsparse.Analysis)
			if err != nil {
				t.Fatalf("pre-parse %s: %v", tc.lang, err)
			}
			defer tree.Release()

			var parses int
			ctx := tsparse.WithParseObserver(t.Context(), func(_ *gotreesitter.Language, _ []byte) {
				parses++
			})
			got := syntaxhealth.AnalyzeWithTree(ctx, tc.lang, "", src, tsparse.Analysis, tree)

			if tc.wantReusedParse && parses != 0 {
				t.Fatalf("AnalyzeWithTree ran %d parses, want 0 (expected reuse)", parses)
			}
			if !tc.wantReusedParse && parses != 1 {
				t.Fatalf("AnalyzeWithTree ran %d parses, want 1 (expected fallback/repair parse)", parses)
			}

			ref := syntaxhealth.Analyze(t.Context(), tc.lang, "", src, tsparse.Analysis)
			if !reflect.DeepEqual(got, ref) {
				t.Fatalf("Report mismatch:\ngot: %+v\nref: %+v", got, ref)
			}
		})
	}
}

func TestAnalyzeWithTreeRejectsMismatchedLanguageAndHonorsCancellation(t *testing.T) {
	goEntry := grammars.DetectLanguageByName("go")
	goTree, err := tsparse.Parse(t.Context(), goEntry.Language(), []byte("package p\n"), tsparse.Analysis)
	if err != nil {
		t.Fatalf("parse go: %v", err)
	}
	defer goTree.Release()

	pySrc := []byte("def ok():\n    return 1\n")
	var parses int
	obsCtx := tsparse.WithParseObserver(t.Context(), func(_ *gotreesitter.Language, _ []byte) {
		parses++
	})
	got := syntaxhealth.AnalyzeWithTree(obsCtx, "python", "", pySrc, tsparse.Analysis, goTree)
	if parses != 1 {
		t.Fatalf("expected 1 fresh parse for mismatched tree language, got %d", parses)
	}
	if got.Status != syntaxhealth.StatusClean || got.Language != "python" {
		t.Fatalf("unexpected mismatched-tree report: %+v", got)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var canceledParses int
	canceledCtx := tsparse.WithParseObserver(ctx, func(_ *gotreesitter.Language, _ []byte) {
		canceledParses++
	})
	canceled := syntaxhealth.AnalyzeWithTree(canceledCtx, "go", "", []byte("package p\n"), tsparse.Analysis, goTree)
	if canceled.Status != syntaxhealth.StatusIncomplete || canceled.Failure == nil || canceledParses != 0 {
		t.Fatalf("canceled AnalyzeWithTree = %+v (parses=%d), want incomplete with 0 parses", canceled, canceledParses)
	}
}

func TestAnalyzeWithTreeConcurrentReads(t *testing.T) {
	src := []byte("package p\nfunc Broken( {\n}\n")
	entry := grammars.DetectLanguageByName("go")
	tree, err := tsparse.Parse(t.Context(), entry.Language(), src, tsparse.Analysis)
	if err != nil {
		t.Fatalf("parse go: %v", err)
	}
	defer tree.Release()

	ref := syntaxhealth.Analyze(t.Context(), "go", "", src, tsparse.Analysis)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var parses int
			ctx := tsparse.WithParseObserver(t.Context(), func(_ *gotreesitter.Language, _ []byte) {
				parses++
			})
			got := syntaxhealth.AnalyzeWithTree(ctx, "go", "", src, tsparse.Analysis, tree)
			if parses != 0 {
				t.Errorf("concurrent AnalyzeWithTree ran %d parses, want 0", parses)
			}
			if !reflect.DeepEqual(got, ref) {
				t.Errorf("concurrent Report mismatch:\ngot: %+v\nref: %+v", got, ref)
			}
		}()
	}
	wg.Wait()
}
