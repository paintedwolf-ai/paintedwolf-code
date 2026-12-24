package search

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	catalogtest "github.com/lycaon/lycaon/internal/testsetup/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCodeIndexSelectionsBoundary(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(rootDir, "pkg"), 0o755))
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(rootDir, "pkg", "a.go"), []byte("package pkg\n"), 0o644))

	cat := sourcecatalog.New()
	root := CodeRoot{Path: rootDir}

	// Negative: absolute paths, globs, and .. traversal are filtered out (never produce lazy subtree selections).
	flags := MatchFlags{
		Include: []string{
			"/etc/passwd",
			"../outside",
			"pkg/../escape",
			"pkg/*.go",
			".",
		},
	}
	sels := codeIndexSelections(ctx, cat, root, nil, flags, false)
	if len(sels) != 1 || len(sels[0].paths) != 0 || sels[0].include {
		t.Fatalf("codeIndexSelections(unsafe flags) = %+v, want single default selection with no paths", sels)
	}

	// Positive: include=true returns single include selection without probing filesystem paths.
	incSels := codeIndexSelections(ctx, cat, root, nil, flags, true)
	if len(incSels) != 1 || !incSels[0].include {
		t.Fatalf("codeIndexSelections(include=true) = %+v, want [{include:true}]", incSels)
	}
}

// A named dependency path that cannot be inspected is a gap in the answer. Only
// one that does not exist is nothing to look at.
func TestNamedDependencyPathThatCannotBeInspectedIsAGap(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	rootDir := codeFixtureRoot(t)
	closed := filepath.Join(rootDir, "node_modules", "toolbar")
	testutil.FailErr(t, "close directory", os.Chmod(closed, 0o000))
	t.Cleanup(func() { testutil.FailErr(t, "open directory", os.Chmod(closed, 0o700)) })
	root := CodeRoot{ProjectID: "p", RootID: t.Name(), Path: rootDir}
	testutil.FailErr(t, "prepare source inventory", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), root.ProjectID,
		sourcecatalog.Root{ID: root.RootID, Path: root.Path}))
	for include, gap := range map[string]bool{"node_modules/toolbar/index.js": true, "node_modules/absent/index.js": false} {
		report, err := NewCodeExecutor(decide.Reranker{}).Run(t.Context(), PlanLeg{Code: &CodePlanLeg{
			Query: TextExpr{Text: "exports"}, PathRoots: []CodeRoot{root}, Lines: true, Flags: MatchFlags{Include: []string{include}},
		}})
		testutil.FailErr(t, "run code leg", err)
		if issues := report.CoverageIssues(ExecutorCode); (len(issues) != 0) != gap {
			t.Errorf("%s: issues = %+v, want a gap %t", include, issues, gap)
		}
	}
}
