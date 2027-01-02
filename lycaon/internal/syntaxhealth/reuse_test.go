package syntaxhealth_test

import (
	"context"
	"reflect"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/lycaon/lycaon/internal/tsparse/tsparsetest"
	"github.com/lycaon/lycaon/internal/workcount"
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

			parsesOp := uuid.NewString()
			ctx := workcount.Operation(t.Context(), parsesOp)
			got := syntaxhealth.AnalyzeWithTree(ctx, tc.lang, "", src, tsparse.Analysis, tree)

			if tc.wantReusedParse && tsparsetest.Total(parsesOp) != 0 {
				t.Fatalf("AnalyzeWithTree ran %d parses, want 0 (expected reuse)", tsparsetest.Total(parsesOp))
			}
			if !tc.wantReusedParse && (tsparsetest.Total(parsesOp) != 1 || tsparsetest.Parses(parsesOp, entry.Language()) != 1) {
				t.Fatalf("AnalyzeWithTree ran %d parses, want 1 %s parse (expected fallback/repair parse)", tsparsetest.Total(parsesOp), tc.lang)
			}

			ref := syntaxhealth.Analyze(t.Context(), tc.lang, "", src, tsparse.Analysis)
			if !reflect.DeepEqual(got, ref) {
				t.Fatalf("Report mismatch:\ngot: %+v\nref: %+v", got, ref)
			}
		})
	}
}

func TestAnalyzeWithTreeRejectsMismatchedLanguageAndHonorsCancellation(t *testing.T) {
	// Identical bytes parsed with Go must NOT be reused when Python analysis is requested,
	// while same-language reuse with identical bytes performs 0 parses.
	sharedSrc := []byte("def f(): pass\n")
	goEntry := grammars.DetectLanguageByName("go")
	goTree, err := tsparse.Parse(t.Context(), goEntry.Language(), sharedSrc, tsparse.Analysis)
	if err != nil {
		t.Fatalf("parse go: %v", err)
	}
	defer goTree.Release()

	sameOp := uuid.NewString()
	sameReport := syntaxhealth.AnalyzeWithTree(workcount.Operation(t.Context(), sameOp), "go", "", sharedSrc, tsparse.Analysis, goTree)
	if tsparsetest.Total(sameOp) != 0 {
		t.Fatalf("expected 0 parses for same-language identical bytes, got %d", tsparsetest.Total(sameOp))
	}
	if sameReport.Status != syntaxhealth.StatusBroken {
		t.Fatalf("expected Go status broken for %q, got %+v", sharedSrc, sameReport)
	}

	pyEntry := grammars.DetectLanguageByName("python")
	parsesOp := uuid.NewString()
	obsCtx := workcount.Operation(t.Context(), parsesOp)
	got := syntaxhealth.AnalyzeWithTree(obsCtx, "python", "", sharedSrc, tsparse.Analysis, goTree)
	if tsparsetest.Total(parsesOp) != 1 || tsparsetest.Parses(parsesOp, pyEntry.Language()) != 1 {
		t.Fatalf("expected 1 fresh python parse for mismatched tree language with identical bytes, got %d", tsparsetest.Total(parsesOp))
	}
	ref := syntaxhealth.Analyze(t.Context(), "python", "", sharedSrc, tsparse.Analysis)
	if !reflect.DeepEqual(got, ref) || got.Status != syntaxhealth.StatusClean || got.Language != "python" {
		t.Fatalf("unexpected mismatched-tree report: got=%+v ref=%+v", got, ref)
	}

	// Same language and length, but different bytes: must NOT reuse.
	mutatedSrc := []byte("def g(): pass\n")
	diffOp := uuid.NewString()
	diffGot := syntaxhealth.AnalyzeWithTree(workcount.Operation(t.Context(), diffOp), "go", "", mutatedSrc, tsparse.Analysis, goTree)
	if tsparsetest.Total(diffOp) != 1 || tsparsetest.Parses(diffOp, goEntry.Language()) != 1 {
		t.Fatalf("expected 1 fresh go parse for same-length different bytes, got %d", tsparsetest.Total(diffOp))
	}
	diffRef := syntaxhealth.Analyze(t.Context(), "go", "", mutatedSrc, tsparse.Analysis)
	if !reflect.DeepEqual(diffGot, diffRef) {
		t.Fatalf("different-bytes report mismatch: got=%+v ref=%+v", diffGot, diffRef)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	canceledParsesOp := uuid.NewString()
	canceledCtx := workcount.Operation(ctx, canceledParsesOp)
	canceled := syntaxhealth.AnalyzeWithTree(canceledCtx, "go", "", sharedSrc, tsparse.Analysis, goTree)
	if canceled.Status != syntaxhealth.StatusIncomplete || canceled.Failure == nil || tsparsetest.Total(canceledParsesOp) != 0 {
		t.Fatalf("canceled AnalyzeWithTree = %+v (parses=%d), want incomplete with 0 parses", canceled, tsparsetest.Total(canceledParsesOp))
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
			parsesOp := uuid.NewString()
			ctx := workcount.Operation(t.Context(), parsesOp)
			got := syntaxhealth.AnalyzeWithTree(ctx, "go", "", src, tsparse.Analysis, tree)
			if tsparsetest.Total(parsesOp) != 0 {
				t.Errorf("concurrent AnalyzeWithTree ran %d parses, want 0", tsparsetest.Total(parsesOp))
			}
			if !reflect.DeepEqual(got, ref) {
				t.Errorf("concurrent Report mismatch:\ngot: %+v\nref: %+v", got, ref)
			}
		}()
	}
	wg.Wait()
}
