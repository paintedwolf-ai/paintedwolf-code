package survey

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/summarize"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func newSurveyBoundaryFixture(t *testing.T) (root string, outside string, boundary *sandbox.Boundary, tctx tools.ToolContext) {
	t.Helper()
	root = t.TempDir()
	outside = t.TempDir()

	testutil.FailErr(t, "write outside secret", os.WriteFile(filepath.Join(outside, "secret.go"), []byte("package secret\nfunc SecretFunc() {}\n"), 0o600))
	testutil.FailErr(t, "write in-root README", os.WriteFile(filepath.Join(root, "README.md"), []byte("See `pkg/main.go` and `../"+filepath.Base(outside)+"/secret.go` and `escape.go`.\n"), 0o600))
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(root, "pkg"), 0o755))
	testutil.FailErr(t, "write pkg/main.go", os.WriteFile(filepath.Join(root, "pkg", "main.go"), []byte("package pkg\nfunc HelloNeedle() {}\n"), 0o600))
	testutil.FailErr(t, "symlink escape file", os.Symlink(filepath.Join(outside, "secret.go"), filepath.Join(root, "escape.go")))
	testutil.FailErr(t, "symlink escape dir", os.Symlink(outside, filepath.Join(root, "escape-dir")))

	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load profiles", err)
	boundary = sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, profiles)
	tctx = tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: toolprofiles.DefaultToolProfileID, ProjectID: "proj-c12"},
		Source: tools.InvocationSource{
			Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}},
		},
	}
	return root, outside, boundary, tctx
}

func TestFindRootBoundary(t *testing.T) {
	t.Parallel()
	_, outside, boundary, tctx := newSurveyBoundaryFixture(t)

	// Positive: ProbeFindRecords finds in-root file.
	records, total, err := ProbeFindRecords(t.Context(), boundary, nil, tctx, "pkg", "*.go", "find", 10)
	testutil.FailErr(t, "ProbeFindRecords in-root", err)
	if total != 1 || len(records) != 1 {
		t.Fatalf("ProbeFindRecords(pkg) = total=%d len=%d, want 1", total, len(records))
	}

	// Negative 1: parent traversal path is refused.
	if _, _, err := ProbeFindRecords(t.Context(), boundary, nil, tctx, "../"+filepath.Base(outside), "*", "find", 10); err == nil {
		t.Fatal("ProbeFindRecords admitted parent traversal")
	}

	// Negative 2: symlinked directory escaping root is refused.
	if _, _, err := ProbeFindRecords(t.Context(), boundary, nil, tctx, "escape-dir", "*", "find", 10); err == nil {
		t.Fatal("ProbeFindRecords admitted symlinked directory escaping root")
	}
}

func TestSummarizeRelationsPatternsAndTreesBoundary(t *testing.T) {
	t.Parallel()
	root, outside, boundary, tctx := newSurveyBoundaryFixture(t)

	reads := projectpaths.NewReadSession(boundary, tctx)
	t.Cleanup(reads.Close)
	access := &summaryAccess{
		reads:        reads,
		boundary:     boundary,
		projectID:    tctx.Identity.ProjectID,
		profileID:    tctx.ProfileID(),
		activeRoot:   root,
		roots:        tctx.Source.Roots,
		activeRootID: "r1",
	}
	caps := summarize.DefaultCaps()
	sources := &summarySources{
		access:       access,
		caps:         caps,
		moduleImport: func(context.Context, string) string { return "" },
	}
	relations := &summaryRelations{access: access, sources: sources, caps: caps}
	trees := &summaryTrees{access: access, sources: sources, caps: caps}
	patterns := &summaryPatterns{access: access, sources: sources, trees: trees, caps: caps}

	traversal := "../" + filepath.Base(outside) + "/secret.go"

	// 1. resolveDocRef (#781): positive resolves in-root file; negative refuses traversal and symlink escape.
	if got, ok := relations.resolveDocRef(t.Context(), ".", "pkg/main.go"); !ok || got != "pkg/main.go" {
		t.Fatalf("resolveDocRef(pkg/main.go) = (%q, %v), want (pkg/main.go, true)", got, ok)
	}
	if got, ok := relations.resolveDocRef(t.Context(), ".", traversal); ok {
		t.Fatalf("resolveDocRef admitted traversal: %q", got)
	}
	if got, ok := relations.resolveDocRef(t.Context(), ".", "escape.go"); ok {
		t.Fatalf("resolveDocRef admitted symlink escape: %q", got)
	}

	// 2. seedDocLinkTargets (#782) & resolveDocRefAny (#783): resolves in-root
	// target only, never traversal or symlink escape.
	seeds := relations.seedDocLinkTargets(t.Context(), ".", 10)
	foundMain := false
	for _, s := range seeds {
		if s == "pkg/main.go" {
			foundMain = true
		}
		if strings.Contains(s, "secret.go") || s == "escape.go" {
			t.Fatalf("seedDocLinkTargets leaked out-of-root ref: %q", s)
		}
	}
	if !foundMain {
		t.Fatalf("seedDocLinkTargets missing pkg/main.go: %+v", seeds)
	}
	if got, ok := relations.resolveDocRefAny(t.Context(), ".", traversal); ok {
		t.Fatalf("resolveDocRefAny admitted traversal: %q", got)
	}
	if got, ok := relations.resolveDocRefAny(t.Context(), ".", "escape.go"); ok {
		t.Fatalf("resolveDocRefAny admitted symlink escape: %q", got)
	}

	// 3. sampleOutlineIdentifiers (#785): positive extracts symbol from in-root file; negative refuses traversal/symlink.
	if syms := patterns.sampleOutlineIdentifiers(t.Context(), "pkg/main.go", 8); len(syms) == 0 {
		t.Fatal("sampleOutlineIdentifiers(pkg/main.go) returned no identifiers")
	}
	if syms := patterns.sampleOutlineIdentifiers(t.Context(), traversal, 8); len(syms) != 0 {
		t.Fatalf("sampleOutlineIdentifiers admitted traversal: %+v", syms)
	}
	if syms := patterns.sampleOutlineIdentifiers(t.Context(), "escape.go", 8); len(syms) != 0 {
		t.Fatalf("sampleOutlineIdentifiers admitted symlink escape: %+v", syms)
	}

	// 4. warmingChild (#787), buildSubtreeForTarget (#788), buildSubtreeFile (#631):
	// positive builds nodes for in-root paths; negative refuses traversal/escape.
	rootResolved, err := reads.Resolve(t.Context(), ".")
	testutil.FailErr(t, "resolve root", err)
	if child := trees.warmingChild(t.Context(), rootResolved, "pkg"); child == nil || child.Kind != summarize.SubtreeKindDir {
		t.Fatalf("warmingChild(pkg) = %+v, want dir node", child)
	}
	if child := trees.warmingChild(t.Context(), rootResolved, "escape.go"); child != nil {
		t.Fatalf("warmingChild(escape.go) = %+v, want nil for symlink escape", child)
	}
	if node := trees.buildSubtreeForTarget(t.Context(), "pkg/main.go"); node == nil || node.Material.Bytes == 0 {
		t.Fatalf("buildSubtreeForTarget(pkg/main.go) = %+v, want populated file node", node)
	}
	if node := trees.buildSubtreeForTarget(t.Context(), traversal); node != nil {
		t.Fatalf("buildSubtreeForTarget admitted traversal: %+v", node)
	}
	if node := trees.buildSubtreeForTarget(t.Context(), "escape.go"); node != nil {
		t.Fatalf("buildSubtreeForTarget admitted symlink escape: %+v", node)
	}
}

func TestSurveyProbeAndBatchBoundary(t *testing.T) {
	t.Parallel()
	root, outside, boundary, tctx := newSurveyBoundaryFixture(t)
	traversal := "../" + filepath.Base(outside)

	// 1. scanLiteralMatches (#789) & literalCatalogScan.file (#632):
	// positive matches in-root literal; negative refuses traversal and skips symlinks.
	var matches []grepMatch
	err := scanLiteralMatches(t.Context(), boundary, nil, tctx, ".", []string{"HelloNeedle", "SecretFunc"}, sandbox.SurveyOptions{}, func(m grepMatch) {
		matches = append(matches, m)
	})
	testutil.FailErr(t, "scanLiteralMatches in-root", err)
	if len(matches) != 1 || matches[0].Path != "pkg/main.go" {
		t.Fatalf("scanLiteralMatches = %+v, want single match in pkg/main.go", matches)
	}
	if err := scanLiteralMatches(t.Context(), boundary, nil, tctx, traversal, []string{"SecretFunc"}, sandbox.SurveyOptions{}, func(grepMatch) {}); err == nil {
		t.Fatal("scanLiteralMatches admitted parent traversal")
	}

	// Direct literalCatalogScan.file negative test: symlink entry and readFilter-denied entry produce no matches.
	reads := projectpaths.NewReadSession(boundary, tctx)
	t.Cleanup(reads.Close)
	var directMatches []grepMatch
	scan := literalCatalogScan{
		reads:      reads,
		tctx:       tctx,
		root:       tctx.Source.Roots[0],
		readFilter: func(rel string, _ bool) bool { return rel != "pkg/main.go" },
		automaton:  newLiteralAutomaton([]string{"HelloNeedle", "SecretFunc"}),
		visit:      func(m grepMatch) { directMatches = append(directMatches, m) },
	}
	testutil.FailErr(t, "literalCatalogScan.file denied", scan.file(t.Context(), sourcecatalog.Entry{Path: "pkg/main.go"}))
	testutil.FailErr(t, "literalCatalogScan.file symlink", scan.file(t.Context(), sourcecatalog.Entry{Path: "escape.go"}))
	if len(directMatches) != 0 {
		t.Fatalf("literalCatalogScan.file emitted unexpected matches: %+v", directMatches)
	}
	_ = root

	// 2. ProbeGrepBatchRecords / scanSurveyProbeTarget (#790):
	// positive matches in-root pattern; negative refuses traversal and symlink escape.
	batch, _, err := ProbeGrepBatchRecords(t.Context(), boundary, nil, tctx, "pkg/main.go", []SurveyGrepSpec{
		{Label: "needle", Pattern: "HelloNeedle"},
	}, 5)
	testutil.FailErr(t, "ProbeGrepBatchRecords in-root", err)
	if len(batch) != 1 || batch[0].MatchCount != 1 {
		t.Fatalf("ProbeGrepBatchRecords(pkg/main.go) = %+v, want 1 match", batch)
	}
	if _, _, err := ProbeGrepBatchRecords(t.Context(), boundary, nil, tctx, traversal+"/secret.go", []SurveyGrepSpec{
		{Label: "escape", Pattern: "SecretFunc"},
	}, 5); err == nil {
		t.Fatal("ProbeGrepBatchRecords admitted parent traversal")
	}
	if _, _, err := ProbeGrepBatchRecords(t.Context(), boundary, nil, tctx, "escape.go", []SurveyGrepSpec{
		{Label: "escape", Pattern: "SecretFunc"},
	}, 5); err == nil {
		t.Fatal("ProbeGrepBatchRecords admitted symlink escape")
	}
}
