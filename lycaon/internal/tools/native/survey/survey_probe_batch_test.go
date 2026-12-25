package survey

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/internal/tools/safecmd"
)

func TestProbeGrepBatchReadsEachCandidateOnce(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"a.go":    "alpha\n",
		"b.go":    "beta\n",
		"both.go": "alpha beta\n",
	}
	for name, body := range files {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(root, name), []byte(body), 0o644))
	}
	records, stats, err := ProbeGrepBatchRecords(context.Background(), nativefixture.Boundary(t), sourcecatalog.New(), nativefixture.Context(root), ".", []SurveyGrepSpec{
		{Label: "alpha", Pattern: "alpha"},
		{Label: "beta", Pattern: "beta"},
	}, 20)
	testutil.FailErr(t, "batch grep", err)
	if len(records) != 2 || len(records[0].Records) != 2 || len(records[1].Records) != 2 {
		t.Fatalf("records = %#v", records)
	}
	if records[0].MatchCount != 2 || records[1].MatchCount != 2 {
		t.Fatalf("match counts = %#v", records)
	}
	if stats.FilesOpened != len(files) {
		t.Fatalf("files opened = %d want %d (one shared pass)", stats.FilesOpened, len(files))
	}
}

type surveyDrafts struct {
	tools.EditorDocuments
}

func (surveyDrafts) DirtyDocuments(context.Context, string, sourcebranch.ID) ([]tools.EditorDocumentPath, error) {
	text := "draft\n" + strings.Repeat("a", readcaps.MaxFileBytes-7) + "狼 beyond"
	return []tools.EditorDocumentPath{{RootID: "r1", Path: "notes.txt", Text: text}}, nil
}

func TestProbeGrepBatchReadsTheBoundedDraftInsteadOfDisk(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve fixture root", err)
	testutil.FailErr(t, "write saved note", os.WriteFile(filepath.Join(root, "notes.txt"), []byte("saved\n"), 0o644))
	tc := nativefixture.Context(root)
	tc.Identity.ProjectID = "draft-project"
	tc.Source.EditorDocuments = surveyDrafts{}

	results, stats, err := ProbeGrepBatchRecords(t.Context(), nativefixture.Boundary(t), sourcecatalog.New(), tc,
		"notes.txt", []SurveyGrepSpec{
			{Label: "draft", Pattern: "^draft$"},
			{Label: "saved", Pattern: "saved"},
			{Label: "beyond", Pattern: "beyond"},
		}, 5)
	testutil.FailErr(t, "scan draft", err)
	if len(results) != 3 || results[0].MatchCount != 1 || results[1].MatchCount != 0 || results[2].MatchCount != 0 {
		t.Fatalf("results = %#v, want only the bounded draft match", results)
	}
	if stats.FilesOpened != 1 || stats.FilesBytesTruncated != 1 {
		t.Fatalf("stats = %+v, want one truncated source", stats)
	}
}

func TestProbeGrepBatchStructuralCapBoundsSampleNotCoverage(t *testing.T) {
	root := t.TempDir()
	for i := range 20 {
		name := filepath.Join(root, fmt.Sprintf("%03d.go", i))
		body := []byte("package sample\nimport \"fmt\"\nfunc f() { fmt.Println(1) }\n")
		if err := os.WriteFile(name, body, 0o644); err != nil {
			testutil.FailErr(t, "write fixture", err)
		}
	}
	results, _, err := ProbeGrepBatchRecords(context.Background(), nativefixture.Boundary(t), sourcecatalog.New(), nativefixture.Context(root), ".", []SurveyGrepSpec{
		{Label: "calls", Pattern: `fmt.Println($A)`},
	}, 5)
	testutil.FailErr(t, "structural survey", err)
	if len(results) != 1 || results[0].MatchCount != 20 || len(results[0].Records) != 5 {
		t.Fatalf("result = %#v, want exact count 20 and sample 5", results)
	}
}

func TestProbeGrepBatchCapBoundsSampleNotCoverage(t *testing.T) {
	root := t.TempDir()
	for i := range 100 {
		name := filepath.Join(root, fmt.Sprintf("%03d.txt", i))
		testutil.FailErr(t, "write fixture", os.WriteFile(name, []byte("needle\n"), 0o644))
	}
	results, stats, err := ProbeGrepBatchRecords(context.Background(), nativefixture.Boundary(t), sourcecatalog.New(), nativefixture.Context(root), ".", []SurveyGrepSpec{
		{Label: "needle", Pattern: "needle"},
	}, 10)
	testutil.FailErr(t, "batch grep", err)
	if len(results) != 1 || results[0].MatchCount != 100 || len(results[0].Records) != 10 {
		t.Fatalf("result = %#v, want exact count 100 and sample 10", results)
	}
	if stats.FilesOpened != 100 {
		t.Fatalf("files opened = %d want 100 full-scope files", stats.FilesOpened)
	}
}

func TestProbeFindCapBoundsSampleNotCoverage(t *testing.T) {
	root := t.TempDir()
	for i := range 100 {
		name := filepath.Join(root, fmt.Sprintf("%03d.go", i))
		testutil.FailErr(t, "write fixture", os.WriteFile(name, []byte("package sample\n"), 0o644))
	}
	records, total, err := ProbeFindRecords(context.Background(), nativefixture.Boundary(t), sourcecatalog.New(),
		nativefixture.Context(root), ".", "*.go", "go_files", 10)
	testutil.FailErr(t, "find probe", err)
	if total != 100 || len(records) != 10 {
		t.Fatalf("total=%d sample=%d, want exact count 100 and sample 10", total, len(records))
	}
}

// Survey probes refuse patterns, globs and roots they cannot search with the
// code the caller receives.
func TestSurveyProbesRefuseWithTheirCode(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "write fixture", os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n"), 0o644))
	grep := func(path, pattern string) error {
		_, _, _, err := ProbeGrepRecords(t.Context(), nativefixture.Boundary(t), sourcecatalog.New(), nativefixture.Context(root), path, pattern, "probe", 5)
		return err
	}
	find := func(path, glob string) error {
		_, _, err := ProbeFindRecords(t.Context(), nativefixture.Boundary(t), sourcecatalog.New(), nativefixture.Context(root), path, glob, "probe", 5)
		return err
	}
	for name, tc := range map[string]struct {
		err  error
		code policycode.Code
	}{
		"grep pattern over the length bound": {grep(".", strings.Repeat("a", safecmd.GrepMaxPatternLen+1)), policycode.GrepMatchBudget},
		"grep nested repeat":                 {grep(".", "(a+)+b"), policycode.GrepMatchBudget},
		"grep missing root":                  {grep("missing", "package"), policycode.GrepPathNotFound},
		"find missing root":                  {find("missing", "*.go"), policycode.FindPathNotFound},
		"find invalid glob":                  {find(".", "[a"), policycode.SurveyGlobInvalid},
	} {
		if reject := toolrejection.AsToolReject(tc.err); reject == nil || reject.Code != tc.code {
			t.Errorf("%s: err = %v, want %v", name, tc.err, tc.code)
		}
	}
}
