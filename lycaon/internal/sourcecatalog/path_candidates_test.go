package sourcecatalog

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// newTestCatalogWithWatch returns a catalog and a start function for its watch.
// Only the test's own notifications reach the catalog, so no late delivery of a
// fixture write can invalidate a read the test expects to complete.
func newTestCatalogWithWatch(t *testing.T, rootID string) (*Catalog, Root, func()) {
	t.Helper()
	rootPath := t.TempDir()
	c := New()
	c.Trees.treeDir = t.TempDir()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", c.Drain(context.Background())) })
	startWatch := func() {
		unbind := repochange.RegisterObserver(func(_ context.Context, event repochange.Event) {
			if event.ProjectDir == rootPath && event.Kind == repochange.WorktreeChanged && len(event.Paths) > 0 {
				c.InvalidateRoot(rootPath, event.Paths...)
			}
		})
		t.Cleanup(unbind)
		repochangetest.ControlStream(t, rootPath)
		repochangetest.Watch(t, rootPath)
		testutil.WaitFor(t, "watcher coverage complete", func() bool {
			cov := repochange.Coverage(rootPath)
			return cov.Watching && cov.Complete && !cov.Faulted
		})
	}
	return c, Root{ID: rootID, Path: rootPath}, startWatch
}

func collectAllCandidates(t *testing.T, ctx context.Context, it *PathCandidateIterator) []PathCandidate {
	t.Helper()
	var out []PathCandidate
	for {
		page, err := it.NextPage(ctx)
		testutil.FailErr(t, "read candidate page", err)
		if len(page) == 0 {
			return out
		}
		out = append(out, page...)
	}
}

func candidatePaths(candidates []PathCandidate) []string {
	out := make([]string, len(candidates))
	for i, c := range candidates {
		out[i] = c.Path
	}
	return out
}

type orderedEntry struct {
	Path string
	Kind EntryKind
}

func walkAuthorizedOrdered(rootPath string, scope FileScope, startRel string, resumeAfter string) []orderedEntry {
	walkRoot := rootPath
	if startRel != "" && startRel != "." {
		walkRoot = filepath.Join(rootPath, filepath.FromSlash(startRel))
	}
	var out []orderedEntry
	seen := make(map[string]struct{})
	_ = filepath.WalkDir(walkRoot, func(abs string, d fs.DirEntry, walkErr error) error {
		rel, relErr := filepath.Rel(rootPath, abs)
		if relErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if rel != "." && skippedIndexPath(rel) {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !scope.IncludeHidden && rel != "." && hiddenIndexPath(rel) {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if scope.Audience != HumanAudience && rel != "." && agentMetadataPath(rel) {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if resumeAfter != "" && CompareTraversalOrder(rel, resumeAfter) <= 0 {
			return nil
		}
		if _, dup := seen[rel]; dup {
			return nil
		}
		if walkErr != nil {
			seen[rel] = struct{}{}
			out = append(out, orderedEntry{Path: rel, Kind: EntryKindDir})
			return nil
		}
		info, statErr := os.Lstat(abs)
		if statErr != nil {
			return nil
		}
		seen[rel] = struct{}{}
		out = append(out, orderedEntry{
			Path: rel,
			Kind: DeriveEntryKind(
				info.Mode().IsRegular(),
				info.IsDir(),
				info.Mode()&os.ModeSymlink != 0,
				uint32(info.Mode()),
				true,
			),
		})
		return nil
	})
	slices.SortFunc(out, func(a, b orderedEntry) int {
		return CompareTraversalOrder(a.Path, b.Path)
	})
	return out
}

func TestDeriveEntryKindRequiresPositiveEvidence(t *testing.T) {
	cases := []struct {
		name           string
		regular        bool
		isDir          bool
		isSymlink      bool
		mode           uint32
		parentObserved bool
		want           EntryKind
	}{
		{name: "unobserved parent hides regular", regular: true, mode: 0o644, parentObserved: false, want: EntryKindUnknown},
		{name: "unobserved parent hides dir even with mode", isDir: true, mode: uint32(os.ModeDir | 0o755), parentObserved: false, want: EntryKindUnknown},
		{name: "omitted regular bit does not prove dir or link", regular: false, isDir: false, isSymlink: false, mode: 0, parentObserved: true, want: EntryKindUnknown},
		{name: "positive regular", regular: true, mode: 0o644, parentObserved: true, want: EntryKindRegular},
		{name: "positive dir", isDir: true, mode: uint32(os.ModeDir | 0o755), parentObserved: true, want: EntryKindDir},
		{name: "symlink to file", isSymlink: true, mode: uint32(os.ModeSymlink | 0o777), parentObserved: true, want: EntryKindSymlink},
		{name: "symlink to dir stays symlink", isSymlink: true, isDir: true, mode: uint32(os.ModeSymlink | 0o777), parentObserved: true, want: EntryKindSymlink},
		{name: "named pipe is other", mode: uint32(os.ModeNamedPipe | 0o644), parentObserved: true, want: EntryKindOther},
	}
	for _, tc := range cases {
		if got := DeriveEntryKind(tc.regular, tc.isDir, tc.isSymlink, tc.mode, tc.parentObserved); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestPathCandidatesOrderPunctuationSiblingsByComponent(t *testing.T) {
	c, root, startWatch := newTestCatalogWithWatch(t, "punct-root")
	for _, rel := range []string{
		"a/b/c.txt",
		"a/b-1.txt",
		"a!b",
		"a-b",
		"a.b",
		"a_b",
	} {
		writeIndexFile(t, root.Path, rel, "x")
	}
	startWatch()
	reader := waitIndex(t, c, root)
	defer func() { _ = reader.Close() }()

	wantAll := []string{
		".",
		"a",
		"a/b",
		"a/b/c.txt",
		"a/b-1.txt",
		"a!b",
		"a-b",
		"a.b",
		"a_b",
	}

	// Verify streaming DFS mode with small pages (PageSize=2).
	it, err := reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:    FileScope{Audience: HumanAudience, IncludeHidden: true},
		PageSize: 2,
	})
	testutil.FailErr(t, "open dfs candidates", err)
	defer func() { _ = it.Close() }()
	gotAll := candidatePaths(collectAllCandidates(t, t.Context(), it))
	if !slices.Equal(gotAll, wantAll) {
		t.Fatalf("dfs order mismatch:\ngot:  %v\nwant: %v", gotAll, wantAll)
	}

	// Verify selective predicate mode preserves exact component traversal order.
	selIt, err := reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
		RequiredLiterals:      []string{"b"},
		LiteralsCaseSensitive: true,
		PageSize:              2,
	})
	testutil.FailErr(t, "open selective candidates", err)
	defer func() { _ = selIt.Close() }()
	gotSel := candidatePaths(collectAllCandidates(t, t.Context(), selIt))
	wantSel := []string{
		"a/b",
		"a/b/c.txt",
		"a/b-1.txt",
		"a!b",
		"a-b",
		"a.b",
		"a_b",
	}
	if !slices.Equal(gotSel, wantSel) {
		t.Fatalf("selective order mismatch:\ngot:  %v\nwant: %v", gotSel, wantSel)
	}
}

func TestPathCandidatesPredicatesAndResidualSafety(t *testing.T) {
	c, root, startWatch := newTestCatalogWithWatch(t, "pred-root")
	for _, rel := range []string{
		"src/Alpha.go",
		"src/alpha_test.go",
		"src/nested/beta.txt",
		"docs/Älpha.SQL",
		".hidden/secret.txt",
		".paintedwolf/rules.yaml",
	} {
		writeIndexFile(t, root.Path, rel, "content")
	}
	startWatch()
	reader := waitIndex(t, c, root)
	defer func() { _ = reader.Close() }()

	// Exact basename (ASCII case-insensitive): retains ASCII match and non-ASCII
	// Unicode case-fold residual ("docs/Älpha.SQL"), excluding unrelated ASCII files.
	it, err := reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
		BasenameExact:         "alpha.go",
		BasenameCaseSensitive: false,
	})
	testutil.FailErr(t, "basename exact", err)
	got := candidatePaths(collectAllCandidates(t, t.Context(), it))
	testutil.FailErr(t, "close exact", it.Close())
	if !it.Proof().ProvenExclusion || !slices.Equal(got, []string{"docs/Älpha.SQL", "src/Alpha.go"}) {
		t.Fatalf("basename exact: proven=%v got=%v", it.Proof().ProvenExclusion, got)
	}

	// Basename prefix + subtree + kind filter (all entries under src/ are ASCII).
	it, err = reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
		SubtreePrefix:         "src",
		BasenamePrefix:        "alpha",
		BasenameCaseSensitive: false,
		Kinds:                 []EntryKind{EntryKindRegular},
	})
	testutil.FailErr(t, "basename prefix", err)
	got = candidatePaths(collectAllCandidates(t, t.Context(), it))
	testutil.FailErr(t, "close prefix", it.Close())
	if !slices.Equal(got, []string{"src/Alpha.go", "src/alpha_test.go"}) {
		t.Fatalf("basename prefix got=%v", got)
	}

	// Simple ASCII subsequence screening: retains match and non-ASCII residual.
	it, err = reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:                    FileScope{Audience: HumanAudience, IncludeHidden: true},
		Subsequence:              "snb",
		SubsequenceCaseSensitive: false,
	})
	testutil.FailErr(t, "subsequence", err)
	got = candidatePaths(collectAllCandidates(t, t.Context(), it))
	testutil.FailErr(t, "close subsequence", it.Close())
	if !it.Proof().ProvenExclusion || !slices.Equal(got, []string{"docs/Älpha.SQL", "src/nested/beta.txt"}) {
		t.Fatalf("subsequence: proven=%v got=%v", it.Proof().ProvenExclusion, got)
	}

	// Non-ASCII case-insensitive query cannot prove exclusion -> broadens scan, keeps Älpha.SQL.
	it, err = reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
		BasenameExact:         "älpha.sql",
		BasenameCaseSensitive: false,
	})
	testutil.FailErr(t, "non-ascii case-insensitive", err)
	got = candidatePaths(collectAllCandidates(t, t.Context(), it))
	testutil.FailErr(t, "close non-ascii", it.Close())
	if it.Proof().ProvenExclusion {
		t.Fatal("expected ProvenExclusion=false for non-ASCII case-insensitive basename")
	}
	if !slices.Contains(got, "docs/Älpha.SQL") {
		t.Fatalf("broadened scan dropped non-ASCII file: %v", got)
	}

	// Agent audience excludes .paintedwolf metadata; IncludeHidden=false excludes .hidden
	// while still descending from root "." into visible directories.
	it, err = reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope: FileScope{Audience: AgentAudience, IncludeHidden: true},
		Kinds: []EntryKind{EntryKindRegular},
	})
	testutil.FailErr(t, "agent scope", err)
	got = candidatePaths(collectAllCandidates(t, t.Context(), it))
	testutil.FailErr(t, "close agent scope", it.Close())
	if slices.Contains(got, ".paintedwolf/rules.yaml") || !slices.Contains(got, ".hidden/secret.txt") {
		t.Fatalf("agent scope unexpected paths: %v", got)
	}

	it, err = reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope: FileScope{Audience: AgentAudience, IncludeHidden: false},
	})
	testutil.FailErr(t, "agent visible scope", err)
	got = candidatePaths(collectAllCandidates(t, t.Context(), it))
	testutil.FailErr(t, "close agent visible scope", it.Close())
	if !slices.Contains(got, ".") || !slices.Contains(got, "src/Alpha.go") || slices.Contains(got, ".hidden/secret.txt") || slices.Contains(got, ".paintedwolf/rules.yaml") {
		t.Fatalf("agent visible scope unexpected paths: %v", got)
	}

	// Unrepresentable query surfaces FrontierUnrepresentableQuery and stays strictly disjoint
	// (0 indexed candidates emitted because "." is covered by frontier).
	it, err = reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:           FileScope{Audience: HumanAudience, IncludeHidden: true},
		Unrepresentable: true,
	})
	testutil.FailErr(t, "unrepresentable", err)
	defer func() { _ = it.Close() }()
	if it.Proof().ProvenExclusion {
		t.Fatal("expected ProvenExclusion=false for unrepresentable query")
	}
	if cands := collectAllCandidates(t, t.Context(), it); len(cands) != 0 {
		t.Fatalf("frontier-covered unrepresentable query emitted %d indexed candidates; want 0", len(cands))
	}
	hasUnrep := false
	for _, f := range it.Frontier() {
		if f.Reason == FrontierUnrepresentableQuery {
			hasUnrep = true
		}
	}
	if !hasUnrep {
		t.Fatalf("expected FrontierUnrepresentableQuery in %+v", it.Frontier())
	}
}

func TestPathCandidatesUnicodeCaseFoldResidual(t *testing.T) {
	const (
		// Place non-ASCII case-fold peers in a separate directory so case-insensitive
		// filesystems (macOS APFS) do not collapse them onto pkg/sample.go and pkg/kelvin.go.
		longSPath  = "u/\u017fample.go" // ſample.go (U+017F folds to 's')
		kelvinPath = "u/\u212aelvin.go" // Kelvin.go (U+212A folds to 'k')
	)
	runSuite := func(t *testing.T, id string, broad bool) {
		t.Helper()
		c, root, startWatch := newTestCatalogWithWatch(t, id)
		writeIndexFile(t, root.Path, longSPath, "package pkg\n")
		writeIndexFile(t, root.Path, kelvinPath, "package pkg\n")
		writeIndexFile(t, root.Path, "pkg/sample.go", "package pkg\n")
		writeIndexFile(t, root.Path, "pkg/kelvin.go", "package pkg\n")
		writeIndexFile(t, root.Path, "pkg/unrelated.txt", "x\n")
		if broad {
			// Exceed selectiveProbeWindow(4) == 64 to force DFS fallback + Go matchesSelective.
			for i := range 80 {
				writeIndexFile(t, root.Path, fmt.Sprintf("bulk/samp_%03d/sample.go", i), "package bulk\n")
				writeIndexFile(t, root.Path, fmt.Sprintf("bulk/kelv_%03d/kelvin.go", i), "package bulk\n")
			}
		}
		startWatch()
		reader := waitIndex(t, c, root)
		defer func() { _ = reader.Close() }()

		scope := FileScope{Audience: HumanAudience, IncludeHidden: true}
		cases := []struct {
			name     string
			query    PathCandidateQuery
			mustHave []string
			mustDrop []string
		}{
			{
				name: "basename_exact_sample",
				query: PathCandidateQuery{
					Scope: scope, BasenameExact: "sample.go", BasenameCaseSensitive: false, PageSize: 4,
				},
				mustHave: []string{"pkg/sample.go", longSPath},
				mustDrop: []string{"pkg/unrelated.txt", "pkg/kelvin.go"},
			},
			{
				name: "basename_exact_kelvin",
				query: PathCandidateQuery{
					Scope: scope, BasenameExact: "kelvin.go", BasenameCaseSensitive: false, PageSize: 4,
				},
				mustHave: []string{"pkg/kelvin.go", kelvinPath},
				mustDrop: []string{"pkg/unrelated.txt", "pkg/sample.go"},
			},
			{
				name: "basename_prefix_samp",
				query: PathCandidateQuery{
					Scope: scope, BasenamePrefix: "samp", BasenameCaseSensitive: false, PageSize: 4,
				},
				mustHave: []string{"pkg/sample.go", longSPath},
				mustDrop: []string{"pkg/unrelated.txt", "pkg/kelvin.go"},
			},
			{
				name: "basename_prefix_kelv",
				query: PathCandidateQuery{
					Scope: scope, BasenamePrefix: "kelv", BasenameCaseSensitive: false, PageSize: 4,
				},
				mustHave: []string{"pkg/kelvin.go", kelvinPath},
				mustDrop: []string{"pkg/unrelated.txt", "pkg/sample.go"},
			},
			{
				name: "required_literal_ample",
				query: PathCandidateQuery{
					Scope: scope, RequiredLiterals: []string{"ample"}, LiteralsCaseSensitive: false, PageSize: 4,
				},
				mustHave: []string{"pkg/sample.go", longSPath},
				mustDrop: []string{"pkg/unrelated.txt", "pkg/kelvin.go"},
			},
			{
				name: "required_literal_kelvin",
				query: PathCandidateQuery{
					Scope: scope, RequiredLiterals: []string{"kelvin"}, LiteralsCaseSensitive: false, PageSize: 4,
				},
				mustHave: []string{"pkg/kelvin.go", kelvinPath},
				mustDrop: []string{"pkg/unrelated.txt", "pkg/sample.go"},
			},
			{
				name: "subsequence_smpl",
				query: PathCandidateQuery{
					Scope: scope, Subsequence: "smpl", SubsequenceCaseSensitive: false, PageSize: 4,
				},
				mustHave: []string{"pkg/sample.go", longSPath},
				mustDrop: []string{"pkg/unrelated.txt", "pkg/kelvin.go"},
			},
		}

		for _, tc := range cases {
			it, err := reader.OpenPathCandidates(t.Context(), tc.query)
			testutil.FailErr(t, tc.name+": open", err)
			got := candidatePaths(collectAllCandidates(t, t.Context(), it))
			testutil.FailErr(t, tc.name+": close", it.Close())
			for _, want := range tc.mustHave {
				if !slices.Contains(got, want) {
					t.Errorf("%s (broad=%t): missing expected candidate %q in %v", tc.name, broad, want, got)
				}
			}
			for _, drop := range tc.mustDrop {
				if slices.Contains(got, drop) {
					t.Errorf("%s (broad=%t): failed to exclude ASCII non-match %q", tc.name, broad, drop)
				}
			}
		}
	}

	t.Run("narrow_selective_probe", func(t *testing.T) {
		runSuite(t, "casefold-narrow", false)
	})
	t.Run("broad_dfs_fallback", func(t *testing.T) {
		runSuite(t, "casefold-broad", true)
	})
}

func TestPathCandidatesBoundedBroadSelectiveAndHonestAccounting(t *testing.T) {
	c, root, startWatch := newTestCatalogWithWatch(t, "bounded-sel-root")
	const totalFiles = 240
	for i := range totalFiles {
		prefix := "other_"
		if i%2 == 0 {
			prefix = "match_"
		}
		writeIndexFile(t, root.Path, fmt.Sprintf("dir/%s%03d.go", prefix, i), "package dir\n")
	}
	startWatch()
	reader := waitIndex(t, c, root)
	defer func() { _ = reader.Close() }()

	// Broad 50%-match selective query with tiny PageSize=3: must fall back to
	// bounded streaming DFS without draining all 120 matches, and stop immediately
	// on early cancellation after page 1.
	ctx, cancel := context.WithCancel(t.Context())
	it, err := reader.OpenPathCandidates(ctx, PathCandidateQuery{
		Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
		RequiredLiterals:      []string{"match_"},
		LiteralsCaseSensitive: true,
		PageSize:              3,
	})
	testutil.FailErr(t, "open broad selective", err)
	page1, err := it.NextPage(ctx)
	testutil.FailErr(t, "broad selective page 1", err)
	if len(page1) != 3 {
		t.Fatalf("page 1 len=%d want 3", len(page1))
	}
	stats := it.Stats()
	if stats.QueryRowsReturned != 3 {
		t.Fatalf("QueryRowsReturned=%d want 3", stats.QueryRowsReturned)
	}
	maxExpectedBuffer := selectiveProbeWindow(3)
	if stats.PeakBuffered > maxExpectedBuffer {
		t.Fatalf("PeakBuffered=%d exceeded bounded window %d", stats.PeakBuffered, maxExpectedBuffer)
	}
	// Honest measured counters on broad selective query: QueryRowsProbed honestly
	// counts the discarded window+1 probe rows plus DFS rows, while QueryRowsReturned==3
	// and PeakBuffered stays bounded.
	if stats.QueryRowsProbed < int64(maxExpectedBuffer+1) {
		t.Fatalf("QueryRowsProbed=%d did not account for discarded window+1 probe (%d)", stats.QueryRowsProbed, maxExpectedBuffer+1)
	}
	cancel()
	if _, err := it.NextPage(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled after early cancel, got %v", err)
	}
	testutil.FailErr(t, "close broad selective", it.Close())

	// Honest measured counters on zero-hit selective probe: no root totals substitution.
	zeroIt, err := reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
		RequiredLiterals:      []string{"nonexistent_needle_xyz"},
		LiteralsCaseSensitive: true,
		PageSize:              8,
	})
	testutil.FailErr(t, "open zero-hit selective", err)
	zeroGot := collectAllCandidates(t, t.Context(), zeroIt)
	zeroStats := zeroIt.Stats()
	testutil.FailErr(t, "close zero-hit", zeroIt.Close())
	if len(zeroGot) != 0 || zeroStats.QueryRowsReturned != 0 || zeroStats.QueryRowsProbed != 0 {
		t.Fatalf("zero-hit expected 0 returned and 0 probed, got returned=%d stats=%+v", len(zeroGot), zeroStats)
	}

	// Scoped query with large unrelated sibling subtree: QueryRowsProbed and
	// QueryRowsExamined must reflect only the scoped subtree, never root totals.
	cScoped, scopedRoot, startScopedWatch := newTestCatalogWithWatch(t, "scoped-honest-root")
	for i := range 6 {
		writeIndexFile(t, scopedRoot.Path, fmt.Sprintf("subA/f%02d.go", i), "package suba\n")
	}
	for i := range 200 {
		writeIndexFile(t, scopedRoot.Path, fmt.Sprintf("subB/u%03d.go", i), "package subb\n")
	}
	startScopedWatch()
	scopedReader := waitIndex(t, cScoped, scopedRoot)
	defer func() { _ = scopedReader.Close() }()
	sIt, err := scopedReader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
		SubtreePrefix:         "subA",
		RequiredLiterals:      []string{"f0"},
		LiteralsCaseSensitive: true,
		PageSize:              8,
	})
	testutil.FailErr(t, "open scoped selective", err)
	sGot := collectAllCandidates(t, t.Context(), sIt)
	sStats := sIt.Stats()
	testutil.FailErr(t, "close scoped selective", sIt.Close())
	if len(sGot) != 6 || sStats.QueryRowsReturned != 6 {
		t.Fatalf("scoped selective got=%d stats=%+v want 6", len(sGot), sStats)
	}
	if sStats.QueryRowsProbed != 6 || sStats.QueryRowsExamined >= 50 {
		t.Fatalf("scoped counters inflated by unrelated sibling subtree: %+v", sStats)
	}
}

func TestPathCandidatesSelectiveNestedAncestorRevocationReplacementAndFinalProbe(t *testing.T) {
	setupSelective := func(t *testing.T, id string) (*Catalog, Root, *PathCandidateIterator, PathCandidate) {
		t.Helper()
		c, root, startWatch := newTestCatalogWithWatch(t, id)
		writeIndexFile(t, root.Path, "p1/sub/target.go", "package p1\n")
		writeIndexFile(t, root.Path, "p2/sub/target.go", "package p2\n")
		startWatch()
		waitIndex(t, c, root)
		// The watcher may still deliver the setup writes, and the fixture
		// invalidates what they name. An invalidated parent is a live frontier
		// that the iterator leaves to the ordinary walk, so wait for a pinned
		// generation that indexes both parents.
		var it *PathCandidateIterator
		testutil.WaitFor(t, "a pinned generation indexes both nested parents", func() bool {
			opened, _, err := c.Trees.OpenPathCandidates(t.Context(), "p", root, 5*time.Second, PathCandidateQuery{
				Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
				RequiredLiterals:      []string{"target.go"},
				LiteralsCaseSensitive: true,
				PageSize:              1,
			})
			testutil.FailErr(t, "open selective nested", err)
			if len(opened.Frontier()) > 0 {
				_ = opened.Close()
				return false
			}
			it = opened
			return true
		})
		t.Cleanup(func() { _ = it.Close() })
		page1, err := it.NextPage(t.Context())
		testutil.FailErr(t, "selective page 1", err)
		if len(page1) != 1 || page1[0].Path != "p1/sub/target.go" {
			t.Fatalf("page 1=%+v want p1/sub/target.go", page1)
		}
		return c, root, it, page1[0]
	}

	t.Run("revoke_second_nested_parent_before_page2", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 000 requires non-root unix")
		}
		_, root, it, p1 := setupSelective(t, "sel-revoke-p2")
		p2Dir := filepath.Join(root.Path, "p2")
		testutil.FailErr(t, "chmod 000 p2", os.Chmod(p2Dir, 0o000))
		t.Cleanup(func() { _ = os.Chmod(p2Dir, 0o755) })
		if page2, err := it.NextPage(t.Context()); !errors.Is(err, ErrCoverageInvalidated) || len(page2) != 0 {
			t.Fatalf("expected ErrCoverageInvalidated and 0 stale rows, got page=%+v err=%v", page2, err)
		}
		if it.LastEmittedPath() != p1.Path {
			t.Fatalf("LastEmittedPath=%q want %q", it.LastEmittedPath(), p1.Path)
		}
		testutil.FailErr(t, "restore p2", os.Chmod(p2Dir, 0o755))
	})

	t.Run("replace_second_nested_parent_with_same_mode_dir_before_page2", func(t *testing.T) {
		_, root, it, p1 := setupSelective(t, "sel-replace-p2")
		p2Dir := filepath.Join(root.Path, "p2")
		p2Info, err := os.Lstat(p2Dir)
		testutil.FailErr(t, "stat p2", err)
		testutil.FailErr(t, "rename p2 away", os.Rename(p2Dir, filepath.Join(root.Path, "p2_backup")))
		testutil.FailErr(t, "mkdir same-mode p2", os.Mkdir(p2Dir, p2Info.Mode().Perm()))
		if page2, err := it.NextPage(t.Context()); !errors.Is(err, ErrCoverageInvalidated) || len(page2) != 0 {
			t.Fatalf("expected ErrCoverageInvalidated on same-mode dir replacement, got page=%+v err=%v", page2, err)
		}
		if it.LastEmittedPath() != p1.Path {
			t.Fatalf("LastEmittedPath=%q want %q", it.LastEmittedPath(), p1.Path)
		}
	})

	t.Run("invalidation_during_final_zero_hit_probe", func(t *testing.T) {
		c, root, startWatch := newTestCatalogWithWatch(t, "sel-final-probe")
		writeIndexFile(t, root.Path, "p1/a.go", "package p1\n")
		startWatch()
		waitIndex(t, c, root)
		it, _, err := c.Trees.OpenPathCandidates(t.Context(), "p", root, 5*time.Second, PathCandidateQuery{
			Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
			RequiredLiterals:      []string{"created_mid_probe.go"},
			LiteralsCaseSensitive: true,
			PageSize:              4,
		})
		testutil.FailErr(t, "open zero-hit probe", err)
		defer func() { _ = it.Close() }()
		it.afterReadHook = func() {
			writeIndexFile(t, root.Path, "p1/created_mid_probe.go", "package p1\n")
			c.InvalidateRoot(root.Path, "p1")
		}
		if page, err := it.NextPage(t.Context()); !errors.Is(err, ErrCoverageInvalidated) || len(page) != 0 {
			t.Fatalf("expected ErrCoverageInvalidated on mid-probe invalidation (no silent stale negative), got page=%+v err=%v", page, err)
		}
		if len(it.Frontier()) == 0 {
			t.Fatal("expected non-empty frontier after mid-probe invalidation")
		}
	})
}

func TestPathCandidatesMidIterationRevalidationBarrier(t *testing.T) {
	setup := func(t *testing.T, id string) (*Catalog, Root, *PathCandidateIterator, []orderedEntry) {
		t.Helper()
		c, root, startWatch := newTestCatalogWithWatch(t, id)
		for _, rel := range []string{"a/01.go", "a/02.go", "b/01.go", "b/02.go", "c/01.go"} {
			writeIndexFile(t, root.Path, rel, "package p\n")
		}
		startWatch()
		waitIndex(t, c, root)
		it, _, err := c.Trees.OpenPathCandidates(t.Context(), "p", root, 5*time.Second, PathCandidateQuery{
			Scope:    FileScope{Audience: HumanAudience, IncludeHidden: true},
			PageSize: 2,
		})
		testutil.FailErr(t, "open barrier iterator", err)
		t.Cleanup(func() { _ = it.Close() })
		page1, err := it.NextPage(t.Context())
		testutil.FailErr(t, "barrier page 1", err)
		if len(page1) != 2 {
			t.Fatalf("page 1 len=%d want 2", len(page1))
		}
		emitted := make([]orderedEntry, len(page1))
		for i, cand := range page1 {
			emitted[i] = orderedEntry{Path: cand.Path, Kind: cand.Kind}
		}
		return c, root, it, emitted
	}

	resumeAndCompare := func(t *testing.T, rootPath string, it *PathCandidateIterator, emitted []orderedEntry) {
		t.Helper()
		if !it.Invalidated() {
			t.Fatal("expected iterator.Invalidated() == true")
		}
		last := it.LastEmittedPath()
		if last == "" || last != emitted[len(emitted)-1].Path {
			t.Fatalf("LastEmittedPath=%q want %q", last, emitted[len(emitted)-1].Path)
		}
		seen := make(map[string]struct{}, len(emitted))
		for _, e := range emitted {
			seen[e.Path] = struct{}{}
		}
		merged := append([]orderedEntry(nil), emitted...)
		err := it.VisitFrontier(t.Context(), func(f LiveFrontierScope) error {
			if f.ResumeAfter != last {
				t.Errorf("frontier scope %+v missing ResumeAfter=%q", f, last)
			}
			for _, e := range walkAuthorizedOrdered(rootPath, FileScope{Audience: HumanAudience, IncludeHidden: true}, f.Path, f.ResumeAfter) {
				if _, dup := seen[e.Path]; dup {
					t.Errorf("duplicate path %q across emitted page 1 and resumed frontier", e.Path)
				}
				seen[e.Path] = struct{}{}
				merged = append(merged, e)
			}
			return nil
		})
		testutil.FailErr(t, "visit resumed frontier", err)
		// Assert exact un-sorted ordered delivery (page 1 followed directly by resumed frontier).
		want := walkAuthorizedOrdered(rootPath, FileScope{Audience: HumanAudience, IncludeHidden: true}, ".", "")
		if !slices.Equal(merged, want) {
			t.Fatalf("resumed un-sorted ordered sequence mismatch:\ngot:  %v\nwant: %v", merged, want)
		}
	}

	t.Run("stale_negative_create_after_page1", func(t *testing.T) {
		c, root, it, emitted := setup(t, "barrier-create")
		writeIndexFile(t, root.Path, "b/03_new.go", "package b\n")
		c.InvalidateRoot(root.Path, "b")
		if _, err := it.NextPage(t.Context()); !errors.Is(err, ErrCoverageInvalidated) {
			t.Fatalf("expected ErrCoverageInvalidated on stale negative, got %v", err)
		}
		resumeAndCompare(t, root.Path, it, emitted)
	})

	t.Run("stale_positive_delete_after_page1", func(t *testing.T) {
		c, root, it, emitted := setup(t, "barrier-delete")
		testutil.FailErr(t, "delete unemitted file", os.Remove(filepath.Join(root.Path, "b/02.go")))
		c.InvalidateRoot(root.Path, "b")
		if _, err := it.NextPage(t.Context()); !errors.Is(err, ErrCoverageInvalidated) {
			t.Fatalf("expected ErrCoverageInvalidated on stale positive, got %v", err)
		}
		resumeAndCompare(t, root.Path, it, emitted)
	})

	t.Run("detach_after_page1", func(t *testing.T) {
		c, root, it, emitted := setup(t, "barrier-detach")
		testutil.FailErr(t, "release root", c.Trees.ReleaseTreeRoot(t.Context(), root.Path))
		if _, err := it.NextPage(t.Context()); !errors.Is(err, ErrCoverageInvalidated) {
			t.Fatalf("expected ErrCoverageInvalidated on detach, got %v", err)
		}
		if !it.Proof().Retired {
			t.Fatalf("expected Proof().Retired=true, got %+v", it.Proof())
		}
		resumeAndCompare(t, root.Path, it, emitted)
	})

	t.Run("permission_revocation_after_page1", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 000 requires non-root unix")
		}
		_, root, it, emitted := setup(t, "barrier-chmod")
		// Page 1 emitted "." and "a", so DFS stack top is "a". Revoke "a" permissions
		// directly without calling InvalidateRoot to prove delivery-time access check.
		aDir := filepath.Join(root.Path, "a")
		testutil.FailErr(t, "chmod 000 a", os.Chmod(aDir, 0o000))
		t.Cleanup(func() { _ = os.Chmod(aDir, 0o755) })
		if _, err := it.NextPage(t.Context()); !errors.Is(err, ErrCoverageInvalidated) {
			t.Fatalf("expected ErrCoverageInvalidated on chmod 000, got %v", err)
		}
		if it.LastEmittedPath() != emitted[len(emitted)-1].Path {
			t.Fatalf("LastEmittedPath=%q want %q", it.LastEmittedPath(), emitted[len(emitted)-1].Path)
		}
		testutil.FailErr(t, "restore a", os.Chmod(aDir, 0o755))
	})
}

func TestPathCandidatesDisjointOrderedSequenceAcrossMutations(t *testing.T) {
	c, root, startWatch := newTestCatalogWithWatch(t, "union-root")
	rootPath := root.Path
	writeIndexFile(t, rootPath, "src/main.go", "package main\n")
	writeIndexFile(t, rootPath, "src/delete_me.go", "package main\n")
	writeIndexFile(t, rootPath, "src/sub/util.go", "package sub\n")
	writeIndexFile(t, rootPath, ".hidden/cfg.toml", "k=1\n")
	writeIndexFile(t, rootPath, ".paintedwolf/rules.yaml", "rules: []\n")
	testutil.FailErr(t, "symlink file", os.Symlink("main.go", filepath.Join(rootPath, "src", "link_main.go")))
	testutil.FailErr(t, "symlink dir", os.Symlink("sub", filepath.Join(rootPath, "src", "link_sub")))
	startWatch()

	verifyExactOrderedDisjoint := func(stage string, scope FileScope, followSymlinks bool) {
		t.Helper()
		it, _, err := c.Trees.OpenPathCandidates(t.Context(), "p", root, 5*time.Second, PathCandidateQuery{
			Scope:          scope,
			FollowSymlinks: followSymlinks,
			PageSize:       3,
		})
		testutil.FailErr(t, stage+": open candidates", err)
		defer func() { _ = it.Close() }()

		cands := collectAllCandidates(t, t.Context(), it)
		indexed := make([]orderedEntry, 0, len(cands))
		for i, cand := range cands {
			if i > 0 && CompareTraversalOrder(cands[i-1].Path, cand.Path) >= 0 {
				t.Fatalf("%s: indexed stream out of traversal order at %q -> %q", stage, cands[i-1].Path, cand.Path)
			}
			indexed = append(indexed, orderedEntry{Path: cand.Path, Kind: cand.Kind})
		}

		var live []orderedEntry
		err = it.VisitFrontier(t.Context(), func(f LiveFrontierScope) error {
			for _, e := range walkAuthorizedOrdered(rootPath, scope, f.Path, f.ResumeAfter) {
				if len(live) > 0 && CompareTraversalOrder(live[len(live)-1].Path, e.Path) >= 0 {
					t.Errorf("%s: live frontier stream out of traversal order or duplicate at %q -> %q", stage, live[len(live)-1].Path, e.Path)
				}
				live = append(live, e)
			}
			return nil
		})
		testutil.FailErr(t, stage+": visit frontier", err)

		// Perform an exact two-way ordered merge (NO post-hoc sorting!) and assert
		// strict disjointness + exact un-sorted sequence equality.
		merged := make([]orderedEntry, 0, len(indexed)+len(live))
		i, j := 0, 0
		for i < len(indexed) && j < len(live) {
			cmp := CompareTraversalOrder(indexed[i].Path, live[j].Path)
			if cmp == 0 {
				t.Fatalf("%s: overlap between indexed candidates and live frontier on path %q", stage, indexed[i].Path)
			}
			if cmp < 0 {
				merged = append(merged, indexed[i])
				i++
			} else {
				merged = append(merged, live[j])
				j++
			}
		}
		merged = append(merged, indexed[i:]...)
		merged = append(merged, live[j:]...)

		want := walkAuthorizedOrdered(rootPath, scope, ".", "")
		if !slices.Equal(merged, want) {
			t.Fatalf("%s: exact un-sorted ordered sequence mismatch:\ngot:  %v\nwant: %v", stage, merged, want)
		}
	}

	humanAll := FileScope{Audience: HumanAudience, IncludeHidden: true}
	agentVis := FileScope{Audience: AgentAudience, IncludeHidden: false}

	// Stage 1: initial settled tree (clean, visible-only, and partial symlink frontier).
	waitIndex(t, c, root)
	verifyExactOrderedDisjoint("initial-human", humanAll, false)
	verifyExactOrderedDisjoint("initial-agent-visible", agentVis, false)
	verifyExactOrderedDisjoint("initial-follow-symlinks-disjoint", humanAll, true)

	// Stage 2: create + rename + delete.
	writeIndexFile(t, rootPath, "src/created.go", "package src\n")
	testutil.FailErr(t, "rename", os.Rename(filepath.Join(rootPath, "src/sub/util.go"), filepath.Join(rootPath, "src/sub/renamed.go")))
	testutil.FailErr(t, "delete", os.Remove(filepath.Join(rootPath, "src/delete_me.go")))
	c.InvalidateRoot(rootPath, "src", "src/sub")
	waitIndex(t, c, root)
	verifyExactOrderedDisjoint("mutated-human", humanAll, false)

	// Stage 3: unreadable directory (fault) on unix when not root.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		refusedDir := filepath.Join(rootPath, "locked")
		writeIndexFile(t, rootPath, "locked/inner.txt", "secret")
		testutil.FailErr(t, "chmod locked", os.Chmod(refusedDir, 0o000))
		t.Cleanup(func() { _ = os.Chmod(refusedDir, 0o755) })
		c.InvalidateRoot(rootPath, ".", "locked")
		waitIndex(t, c, root)

		it, _, err := c.Trees.OpenPathCandidates(t.Context(), "p", root, 5*time.Second, PathCandidateQuery{
			Scope:         humanAll,
			SubtreePrefix: "locked",
		})
		testutil.FailErr(t, "open with locked dir", err)
		frontier := it.Frontier()
		testutil.FailErr(t, "close locked it", it.Close())
		foundFault := false
		for _, f := range frontier {
			if f.Path == "locked" && f.Reason == FrontierFault {
				foundFault = true
			}
		}
		if !foundFault {
			t.Fatalf("expected locked dir fault in frontier, got %+v", frontier)
		}
		verifyExactOrderedDisjoint("locked-dir", humanAll, false)
		testutil.FailErr(t, "restore locked", os.Chmod(refusedDir, 0o755))
	}
}

func TestScopeCoverageProofSurfacesWatcherGapInvalidationWarmingAndDetach(t *testing.T) {
	// 1. Unwatched root -> FrontierWatcherGap + 0 indexed candidates (strict disjointness).
	cUnwatched, unwatchedRoot := indexFixture(t)
	writeIndexFile(t, unwatchedRoot.Path, "a.go", "package a\n")
	unwatchedReader := waitIndex(t, cUnwatched, unwatchedRoot)
	defer func() { _ = unwatchedReader.Close() }()
	itUnwatched, err := unwatchedReader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true},
	})
	testutil.FailErr(t, "open unwatched", err)
	if itUnwatched.Proof().WatcherComplete || itUnwatched.Proof().Clean() {
		t.Fatalf("unwatched root claimed clean proof: %+v", itUnwatched.Proof())
	}
	if len(itUnwatched.Frontier()) == 0 || itUnwatched.Frontier()[0].Reason != FrontierWatcherGap {
		t.Fatalf("unwatched root frontier=%+v want FrontierWatcherGap", itUnwatched.Frontier())
	}
	if cands := collectAllCandidates(t, t.Context(), itUnwatched); len(cands) != 0 {
		t.Fatalf("unwatched root emitted %d indexed candidates overlapping FrontierWatcherGap", len(cands))
	}
	testutil.FailErr(t, "close unwatched it", itUnwatched.Close())

	// 2. Watched + settled root -> Clean proof, empty frontier, then stale negative + detach.
	c, root, startWatch := newTestCatalogWithWatch(t, "proof-root")
	rootPath := root.Path
	writeIndexFile(t, rootPath, "src/a.go", "package src\n")
	testutil.FailErr(t, "symlink", os.Symlink("a.go", filepath.Join(rootPath, "src/link.go")))
	startWatch()
	reader := waitIndex(t, c, root)

	itClean, err := reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true},
	})
	testutil.FailErr(t, "open clean", err)
	if !itClean.Proof().Clean() || len(itClean.Frontier()) != 0 {
		t.Fatalf("settled watched root not clean: proof=%+v frontier=%+v", itClean.Proof(), itClean.Frontier())
	}
	testutil.FailErr(t, "close clean", itClean.Close())

	// FollowSymlinks surfaces FrontierSymlinkBoundary and omits symlink from indexed candidates.
	itSym, err := reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:          FileScope{Audience: HumanAudience, IncludeHidden: true},
		FollowSymlinks: true,
	})
	testutil.FailErr(t, "open follow symlinks", err)
	if len(itSym.Frontier()) != 1 || itSym.Frontier()[0].Path != "src/link.go" || itSym.Frontier()[0].Reason != FrontierSymlinkBoundary {
		t.Fatalf("symlink frontier=%+v", itSym.Frontier())
	}
	symCands := candidatePaths(collectAllCandidates(t, t.Context(), itSym))
	if slices.Contains(symCands, "src/link.go") {
		t.Fatalf("indexed candidates overlapped FrontierSymlinkBoundary: %v", symCands)
	}
	testutil.FailErr(t, "close sym", itSym.Close())

	// Stale negative: mutate and invalidate "src" while keeping old pinned reader.
	writeIndexFile(t, rootPath, "src/b.go", "package src\n")
	c.InvalidateRoot(rootPath, "src")
	proofAfterInv, frontierAfterInv, err := reader.ValidateScopeCoverage(t.Context(), ".")
	testutil.FailErr(t, "validate after invalidation", err)
	if proofAfterInv.Clean() || len(frontierAfterInv) == 0 {
		t.Fatalf("expected invalidation frontier on pinned reader: proof=%+v frontier=%+v", proofAfterInv, frontierAfterInv)
	}

	// Root detach -> FrontierDetached on pinned reader.
	testutil.FailErr(t, "release root", c.Trees.ReleaseTreeRoot(t.Context(), rootPath))
	proofDetached, frontierDetached, err := reader.ValidateScopeCoverage(t.Context(), ".")
	testutil.FailErr(t, "validate after detach", err)
	if !proofDetached.Retired || proofDetached.Clean() {
		t.Fatalf("expected retired proof after detach: %+v", proofDetached)
	}
	hasDetached := false
	for _, f := range frontierDetached {
		if f.Reason == FrontierDetached {
			hasDetached = true
		}
	}
	if !hasDetached {
		t.Fatalf("expected FrontierDetached in %+v", frontierDetached)
	}
	testutil.FailErr(t, "close pinned reader", reader.Close())

	// 3. Cold/warming root -> frontier-only iterator with FrontierIncompleteGeneration.
	cWarm, warmRoot := indexFixture(t)
	writeIndexFile(t, warmRoot.Path, "src/a.go", "package src\n")
	cWarm.Trees.broker = backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{
		backgroundwork.ResourceDirectory: {Total: 1, PerLane: 1},
		backgroundwork.ResourceMetadata:  {Total: 2, PerLane: 1},
		backgroundwork.ResourceIO:        {Total: 1},
		backgroundwork.ResourceCPU:       {Total: 2},
	})
	hold, err := cWarm.Trees.broker.Acquire(t.Context(), backgroundwork.Request{
		Key: "hold-warm", Lane: warmRoot.Path, Resources: []backgroundwork.Resource{backgroundwork.ResourceDirectory},
	})
	testutil.FailErr(t, "hold directory lease", err)
	defer hold()
	itWarm, status, err := cWarm.Trees.OpenPathCandidates(t.Context(), "p", warmRoot, 0, PathCandidateQuery{
		Scope: FileScope{Audience: HumanAudience, IncludeHidden: true},
	})
	testutil.FailErr(t, "open warming candidates", err)
	if status.State == StateReady {
		t.Fatalf("expected non-ready status while held, got %+v", status)
	}
	if len(itWarm.Frontier()) != 1 || itWarm.Frontier()[0].Reason != FrontierIncompleteGeneration {
		t.Fatalf("warming frontier=%+v want FrontierIncompleteGeneration", itWarm.Frontier())
	}
	if cands := collectAllCandidates(t, t.Context(), itWarm); len(cands) != 0 {
		t.Fatalf("warming iterator returned %d candidates", len(cands))
	}
	testutil.FailErr(t, "close warm it", itWarm.Close())
}

// A tree with more folders than the watch may register leaves the root watched
// and the rest unseen, so nothing under it may be answered from the index.
func TestPathCandidatesStopAtAnIncompleteWatch(t *testing.T) {
	c, root, startWatch := newTestCatalogWithWatch(t, "watch-limit-root")
	writeIndexFile(t, root.Path, "a.go", "package a\n")
	startWatch()
	if repochange.Coverage(root.Path).Recursive {
		t.Skip("one stream covers the whole tree, so no folder limit applies")
	}
	reader := waitIndex(t, c, root)
	defer func() { testutil.FailErr(t, "close reader", reader.Close()) }()
	query := PathCandidateQuery{Scope: FileScope{Audience: HumanAudience, IncludeHidden: true}}
	open, err := reader.OpenPathCandidates(t.Context(), query)
	testutil.FailErr(t, "open under a complete watch", err)
	defer func() { testutil.FailErr(t, "close iterator", open.Close()) }()
	if !open.Proof().Clean() {
		t.Fatalf("proof under a complete watch = %+v, want clean", open.Proof())
	}

	folders := make([]repochange.WatchDirectory, descriptors.MaxWatchDirectories+1)
	for i := range folders {
		folders[i].Path = filepath.Join(root.Path, fmt.Sprintf("folder-%d", i))
	}
	repochange.SeedExistingWatch(t.Context(), root.Path, folders)
	if !repochange.DirWatched(root.Path, ".") || repochange.Coverage(root.Path).Complete {
		t.Fatalf("coverage = %+v, want a watched root with incomplete coverage", repochange.Coverage(root.Path))
	}

	page, err := open.NextPage(t.Context())
	if !errors.Is(err, ErrCoverageInvalidated) || len(page) != 0 {
		t.Fatalf("page after the watch fell short = %v, %v; want ErrCoverageInvalidated", page, err)
	}
	late, err := reader.OpenPathCandidates(t.Context(), query)
	testutil.FailErr(t, "open under an incomplete watch", err)
	defer func() { testutil.FailErr(t, "close late iterator", late.Close()) }()
	for name, it := range map[string]*PathCandidateIterator{"open": open, "late": late} {
		frontier := it.Frontier()
		if it.Proof().Clean() || len(frontier) != 1 || frontier[0].Reason != FrontierWatcherGap {
			t.Fatalf("%s iterator: proof=%+v frontier=%+v, want one watcher gap", name, it.Proof(), frontier)
		}
	}
}

func TestPathCandidatesZeroNewFullPassesAndSeparateTelemetry(t *testing.T) {
	c, root := indexFixture(t)
	// Walk counters are process-wide; an ID per fixture keeps repeated runs separate.
	root.ID = "cand-telemetry-" + filepath.Base(filepath.Dir(root.Path))
	writeIndexFile(t, root.Path, "src/a.go", "package src\n")
	writeIndexFile(t, root.Path, "src/b.go", "package src\n")
	repochangetest.ControlStream(t, root.Path)
	repochangetest.Watch(t, root.Path)
	testutil.WaitFor(t, "watcher coverage complete", func() bool {
		cov := repochange.Coverage(root.Path)
		return cov.Watching && cov.Complete && !cov.Faulted
	})
	waitIndex(t, c, root)

	walks := func() (started, full, completed int64) {
		return catalogWalksStarted.Count(root.ID), catalogWalksFull.Count(root.ID), catalogWalksCompleted.Count(root.ID)
	}
	s0, f0, c0 := walks()
	if s0 != 1 || f0 != 1 || c0 != 1 {
		t.Fatalf("initial walks=(%d,%d,%d) want (1,1,1)", s0, f0, c0)
	}

	beforeWork, err := c.Trees.ProductWorkCounters(t.Context(), "p", root)
	testutil.FailErr(t, "product counters before", err)
	beforeExamined := catalogQueryRowsExamined.Count(root.ID)
	beforeReturned := catalogQueryRowsReturned.Count(root.ID)

	// Warm lookup: zero new catalog walks, increments QueryRowsExamined and QueryRowsReturned.
	it, _, err := c.Trees.OpenPathCandidates(t.Context(), "p", root, time.Second, PathCandidateQuery{
		Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
		RequiredLiterals:      []string{".go"},
		LiteralsCaseSensitive: true,
	})
	testutil.FailErr(t, "warm open candidates", err)
	got := collectAllCandidates(t, t.Context(), it)
	if len(got) != 2 {
		t.Fatalf("warm lookup got %d candidates, want 2", len(got))
	}
	stats := it.Stats()
	testutil.FailErr(t, "close warm it", it.Close())

	s1, f1, c1 := walks()
	if s1 != s0 || f1 != f0 || c1 != c0 {
		t.Fatalf("warm lookup triggered catalog walk: before=(%d,%d,%d) after=(%d,%d,%d)", s0, f0, c0, s1, f1, c1)
	}
	afterWork, err := c.Trees.ProductWorkCounters(t.Context(), "p", root)
	testutil.FailErr(t, "product counters after", err)
	if stats.QueryRowsExamined == 0 || afterWork.QueryRowsExamined <= beforeWork.QueryRowsExamined || catalogQueryRowsExamined.Count(root.ID) <= beforeExamined {
		t.Fatalf("expected QueryRowsExamined > 0: stats=%+v before=%d after=%d", stats, beforeWork.QueryRowsExamined, afterWork.QueryRowsExamined)
	}
	if stats.QueryRowsReturned != 2 || afterWork.QueryRowsReturned != beforeWork.QueryRowsReturned+2 || catalogQueryRowsReturned.Count(root.ID) != beforeReturned+2 {
		t.Fatalf("expected QueryRowsReturned=2: stats=%+v work=%+v", stats, afterWork)
	}

	// Frontier visit telemetry stays separate from catalog pass counters.
	beforeFrontier := catalogFrontierVisits.Count(root.ID)
	itUnrep, _, err := c.Trees.OpenPathCandidates(t.Context(), "p", root, time.Second, PathCandidateQuery{
		Scope:           FileScope{Audience: HumanAudience, IncludeHidden: true},
		Unrepresentable: true,
	})
	testutil.FailErr(t, "open frontier visit", err)
	testutil.FailErr(t, "visit frontier", itUnrep.VisitFrontier(t.Context(), func(LiveFrontierScope) error { return nil }))
	testutil.FailErr(t, "close frontier visit", itUnrep.Close())
	if catalogFrontierVisits.Count(root.ID) <= beforeFrontier {
		t.Fatal("expected catalog_frontier_visits to increment")
	}

	// Ordinary named invalidation on a root without unattributed epoch drift:
	// zero new full passes (started=2, full=1, completed=2).
	cNamed, namedRoot := indexFixture(t)
	namedRoot.ID = "cand-named-inv-" + filepath.Base(filepath.Dir(namedRoot.Path))
	writeIndexFile(t, namedRoot.Path, "src/a.go", "package src\n")
	waitIndex(t, cNamed, namedRoot)
	namedWalks := func() (started, full, completed int64) {
		return catalogWalksStarted.Count(namedRoot.ID), catalogWalksFull.Count(namedRoot.ID), catalogWalksCompleted.Count(namedRoot.ID)
	}
	ns0, nf0, nc0 := namedWalks()
	if ns0 != 1 || nf0 != 1 || nc0 != 1 {
		t.Fatalf("named root initial walks=(%d,%d,%d) want (1,1,1)", ns0, nf0, nc0)
	}
	writeIndexFile(t, namedRoot.Path, "src/c.go", "package src\n")
	cNamed.InvalidateRoot(namedRoot.Path, "src")
	waitIndex(t, cNamed, namedRoot)
	ns1, nf1, nc1 := namedWalks()
	if ns1 != 2 || nf1 != 1 || nc1 != 2 {
		t.Fatalf("named invalidation walks=(%d,%d,%d) want (2,1,2)", ns1, nf1, nc1)
	}
}

func TestPathCandidatesConcurrentReadersAndCancellation(t *testing.T) {
	c, root, startWatch := newTestCatalogWithWatch(t, "concurrent-root")
	for i := range 30 {
		writeIndexFile(t, root.Path, path.Join("pkg", "file_"+string(rune('a'+i%26))+".go"), "package pkg\n")
	}
	startWatch()
	waitIndex(t, c, root)

	// Cancellation mid-iteration returns context.Canceled.
	ctx, cancel := context.WithCancel(t.Context())
	it, _, err := c.Trees.OpenPathCandidates(ctx, "p", root, time.Second, PathCandidateQuery{
		Scope:    FileScope{Audience: HumanAudience, IncludeHidden: true},
		PageSize: 2,
	})
	testutil.FailErr(t, "open cancellable", err)
	page, err := it.NextPage(ctx)
	testutil.FailErr(t, "first page before cancel", err)
	if len(page) != 2 {
		t.Fatalf("first page len=%d want 2", len(page))
	}
	cancel()
	if _, err := it.NextPage(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled after cancel, got %v", err)
	}
	testutil.FailErr(t, "close cancelled", it.Close())

	// Invalidate while an iterator is open, even when readers finish in one scheduling turn.
	opened := make(chan int)
	updated := make(chan struct{})
	defer close(updated)
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(id int) {
			if id == 0 {
				defer close(opened)
			}
			defer wg.Done()
			for iter := range 5 {
				q := PathCandidateQuery{
					Scope:    FileScope{Audience: HumanAudience, IncludeHidden: true},
					PageSize: 4,
				}
				if (id+iter)%2 == 1 {
					q.RequiredLiterals = []string{"file_"}
					q.LiteralsCaseSensitive = true
				}
				rIt, _, openErr := c.Trees.OpenPathCandidates(t.Context(), "p", root, time.Second, q)
				if openErr != nil {
					t.Errorf("reader %d open: %v", id, openErr)
					return
				}
				if id == 0 && iter < 3 {
					opened <- iter
					if _, ok := <-updated; !ok {
						_ = rIt.Close()
						return
					}
				}
				for {
					p, nextErr := rIt.NextPage(t.Context())
					if errors.Is(nextErr, ErrCoverageInvalidated) {
						// Mid-iteration invalidation is expected under concurrent mutation.
						break
					}
					if nextErr != nil {
						t.Errorf("reader %d next: %v", id, nextErr)
						break
					}
					if len(p) == 0 {
						break
					}
				}
				_ = rIt.Frontier()
				_ = rIt.Close()
			}
		}(g)
	}
	for i := range opened {
		writeIndexFile(t, root.Path, path.Join("pkg", "concurrent_"+string(rune('0'+i))+".go"), "package pkg\n")
		c.InvalidateRoot(root.Path, "pkg")
		updated <- struct{}{}
	}
	wg.Wait()
}
