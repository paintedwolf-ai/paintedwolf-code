package sourcecatalog

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
)

func revokeDirectoryAccess(t *testing.T, it *PathCandidateIterator, absDir, relDir string) func() {
	t.Helper()
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		testutil.FailErr(t, "chmod 000 "+relDir, os.Chmod(absDir, 0o000))
		restore := func() { _ = os.Chmod(absDir, 0o755) }
		t.Cleanup(restore)
		return restore
	}
	target := filepath.FromSlash(relDir)
	prev := it.openDirHook
	it.openDirHook = func(osRoot *os.Root, rel string) (*os.File, error) {
		if rel == target {
			return nil, os.ErrPermission
		}
		return osRoot.Open(rel)
	}
	restore := func() { it.openDirHook = prev }
	t.Cleanup(restore)
	return restore
}

func openCandidatesBudget(t testing.TB) (context.Context, time.Duration) {
	t.Helper()
	ctx := t.Context()
	if deadline, ok := testutil.WaitDeadline(t); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		t.Cleanup(cancel)
	}
	return ctx, time.Duration(math.MaxInt64)
}

// newTestCatalogWithWatch returns a catalog over an empty root. startWatch
// opens the root's watch and returns its delivery recorder. Fixture writes
// begun from it are delivered before Await returns, so no late watcher event
// revokes a read the test expects to complete.
func newTestCatalogWithWatch(t *testing.T, rootID string) (*Catalog, Root, func() *repochangetest.Deliveries) {
	t.Helper()
	rootPath := t.TempDir()
	c := New()
	c.Trees.treeDir = t.TempDir()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", c.Drain(context.Background())) })
	startWatch := func() *repochangetest.Deliveries {
		deliveries := repochangetest.RecordDeliveries(t, rootPath)
		unbind := repochange.RegisterObserver(func(_ context.Context, event repochange.Event) {
			if event.ProjectDir == rootPath && event.Kind == repochange.WorktreeChanged && len(event.Paths) > 0 {
				c.InvalidateRoot(rootPath, event.Paths...)
			}
		})
		t.Cleanup(unbind)
		repochangetest.Watch(t, rootPath)
		testutil.WaitFor(t, "watcher coverage complete", func() bool {
			cov := repochange.Coverage(rootPath)
			return cov.Watching && cov.Complete && !cov.Faulted
		})
		repochangetest.SettleWatch(t, rootPath)
		return deliveries
	}
	return c, Root{ID: rootID, Path: rootPath}, startWatch
}

// writeFixture writes each rel under the open watch and waits for delivery.
func writeFixture(t *testing.T, deliveries *repochangetest.Deliveries, body string, rels ...string) {
	t.Helper()
	fixture := deliveries.Begin()
	for _, rel := range rels {
		fixture.Write(t, rel, []byte(body))
	}
	fixture.Await(t)
}

// requireCompleteCandidates fails unless the iterator's proof is clean with no
// live frontier, so its indexed answer, even an empty one, is the whole answer.
func requireCompleteCandidates(t *testing.T, it *PathCandidateIterator) {
	t.Helper()
	if proof, frontier := it.Proof(), it.Frontier(); !proof.Clean() || len(frontier) != 0 {
		t.Fatalf("candidate answer is not complete: proof=%+v frontier=%+v", proof, frontier)
	}
}

func collectCompleteCandidates(t *testing.T, ctx context.Context, it *PathCandidateIterator) []PathCandidate {
	t.Helper()
	requireCompleteCandidates(t, it)
	return collectAllCandidates(t, ctx, it)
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
	writeFixture(t, startWatch(), "x", "a/b/c.txt", "a/b-1.txt", "a!b", "a-b", "a.b", "a_b")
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
	gotAll := candidatePaths(collectCompleteCandidates(t, t.Context(), it))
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
	gotSel := candidatePaths(collectCompleteCandidates(t, t.Context(), selIt))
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
	writeFixture(t, startWatch(), "content",
		"src/Alpha.go", "src/alpha_test.go", "src/nested/beta.txt", "docs/Älpha.SQL", ".hidden/secret.txt", ".paintedwolf/rules.yaml")
	reader := waitIndex(t, c, root)
	defer func() { _ = reader.Close() }()

	// Exact basename (ASCII case-insensitive): retains ASCII match and non-ASCII
	// Unicode case-fold residual ("docs/Älpha.SQL"), excluding unrelated ASCII files.
	it, err := reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:                      FileScope{Audience: HumanAudience, IncludeHidden: true},
		BasenameExact:              "alpha.go",
		BasenameExactCaseSensitive: false,
	})
	testutil.FailErr(t, "basename exact", err)
	got := candidatePaths(collectCompleteCandidates(t, t.Context(), it))
	testutil.FailErr(t, "close exact", it.Close())
	if !it.Proof().ProvenExclusion || !slices.Equal(got, []string{"docs/Älpha.SQL", "src/Alpha.go"}) {
		t.Fatalf("basename exact: proven=%v got=%v", it.Proof().ProvenExclusion, got)
	}

	// Basename prefix + subtree + kind filter (all entries under src/ are ASCII).
	it, err = reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:                       FileScope{Audience: HumanAudience, IncludeHidden: true},
		SubtreePrefix:               "src",
		BasenamePrefix:              "alpha",
		BasenamePrefixCaseSensitive: false,
		Kinds:                       []EntryKind{EntryKindRegular},
	})
	testutil.FailErr(t, "basename prefix", err)
	got = candidatePaths(collectCompleteCandidates(t, t.Context(), it))
	testutil.FailErr(t, "close prefix", it.Close())
	if !slices.Equal(got, []string{"src/Alpha.go", "src/alpha_test.go"}) {
		t.Fatalf("basename prefix got=%v", got)
	}

	// Mixed case: sensitive exact + insensitive prefix must retain "src/Alpha.go".
	it, err = reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:                       FileScope{Audience: HumanAudience, IncludeHidden: true},
		SubtreePrefix:               "src",
		BasenameExact:               "Alpha.go",
		BasenameExactCaseSensitive:  true,
		BasenamePrefix:              "alpha",
		BasenamePrefixCaseSensitive: false,
	})
	testutil.FailErr(t, "mixed basename exact+prefix", err)
	got = candidatePaths(collectCompleteCandidates(t, t.Context(), it))
	testutil.FailErr(t, "close mixed", it.Close())
	if !slices.Equal(got, []string{"src/Alpha.go"}) {
		t.Fatalf("mixed basename exact+prefix got=%v", got)
	}

	// Simple ASCII subsequence screening: retains match and non-ASCII residual.
	it, err = reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:                    FileScope{Audience: HumanAudience, IncludeHidden: true},
		Subsequence:              "snb",
		SubsequenceCaseSensitive: false,
	})
	testutil.FailErr(t, "subsequence", err)
	got = candidatePaths(collectCompleteCandidates(t, t.Context(), it))
	testutil.FailErr(t, "close subsequence", it.Close())
	if !it.Proof().ProvenExclusion || !slices.Equal(got, []string{"docs/Älpha.SQL", "src/nested/beta.txt"}) {
		t.Fatalf("subsequence: proven=%v got=%v", it.Proof().ProvenExclusion, got)
	}

	// Non-ASCII case-insensitive query cannot prove exclusion -> broadens scan, keeps Älpha.SQL.
	it, err = reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:                      FileScope{Audience: HumanAudience, IncludeHidden: true},
		BasenameExact:              "älpha.sql",
		BasenameExactCaseSensitive: false,
	})
	testutil.FailErr(t, "non-ascii case-insensitive", err)
	got = candidatePaths(collectCompleteCandidates(t, t.Context(), it))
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
	got = candidatePaths(collectCompleteCandidates(t, t.Context(), it))
	testutil.FailErr(t, "close agent scope", it.Close())
	if slices.Contains(got, ".paintedwolf/rules.yaml") || !slices.Contains(got, ".hidden/secret.txt") {
		t.Fatalf("agent scope unexpected paths: %v", got)
	}

	it, err = reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope: FileScope{Audience: AgentAudience, IncludeHidden: false},
	})
	testutil.FailErr(t, "agent visible scope", err)
	got = candidatePaths(collectCompleteCandidates(t, t.Context(), it))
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
		setup := startWatch().Begin()
		setup.Write(t, longSPath, []byte("package pkg\n"))
		setup.Write(t, kelvinPath, []byte("package pkg\n"))
		setup.Write(t, "pkg/sample.go", []byte("package pkg\n"))
		setup.Write(t, "pkg/kelvin.go", []byte("package pkg\n"))
		setup.Write(t, "pkg/unrelated.txt", []byte("x\n"))
		if broad {
			// Exceed selectiveProbeWindow(4) == 64 to force DFS fallback + Go matchesSelective.
			for i := range 80 {
				setup.Write(t, fmt.Sprintf("bulk/samp_%03d/sample.go", i), []byte("package bulk\n"))
				setup.Write(t, fmt.Sprintf("bulk/kelv_%03d/kelvin.go", i), []byte("package bulk\n"))
			}
		}
		setup.Await(t)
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
					Scope: scope, BasenameExact: "sample.go", BasenameExactCaseSensitive: false, PageSize: 4,
				},
				mustHave: []string{"pkg/sample.go", longSPath},
				mustDrop: []string{"pkg/unrelated.txt", "pkg/kelvin.go"},
			},
			{
				name: "basename_exact_kelvin",
				query: PathCandidateQuery{
					Scope: scope, BasenameExact: "kelvin.go", BasenameExactCaseSensitive: false, PageSize: 4,
				},
				mustHave: []string{"pkg/kelvin.go", kelvinPath},
				mustDrop: []string{"pkg/unrelated.txt", "pkg/sample.go"},
			},
			{
				name: "basename_prefix_samp",
				query: PathCandidateQuery{
					Scope: scope, BasenamePrefix: "samp", BasenamePrefixCaseSensitive: false, PageSize: 4,
				},
				mustHave: []string{"pkg/sample.go", longSPath},
				mustDrop: []string{"pkg/unrelated.txt", "pkg/kelvin.go"},
			},
			{
				name: "basename_prefix_kelv",
				query: PathCandidateQuery{
					Scope: scope, BasenamePrefix: "kelv", BasenamePrefixCaseSensitive: false, PageSize: 4,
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
			got := candidatePaths(collectCompleteCandidates(t, t.Context(), it))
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
	setup := startWatch().Begin()
	for i := range totalFiles {
		prefix := "other_"
		if i%2 == 0 {
			prefix = "match_"
		}
		setup.Write(t, fmt.Sprintf("dir/%s%03d.go", prefix, i), []byte("package dir\n"))
	}
	setup.Await(t)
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
	requireCompleteCandidates(t, it)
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
	zeroGot := collectCompleteCandidates(t, t.Context(), zeroIt)
	zeroStats := zeroIt.Stats()
	testutil.FailErr(t, "close zero-hit", zeroIt.Close())
	if len(zeroGot) != 0 || zeroStats.QueryRowsReturned != 0 || zeroStats.QueryRowsProbed != 0 {
		t.Fatalf("zero-hit expected 0 returned and 0 probed, got returned=%d stats=%+v", len(zeroGot), zeroStats)
	}

	// Scoped query with large unrelated sibling subtree: QueryRowsProbed and
	// QueryRowsExamined must reflect only the scoped subtree, never root totals.
	cScoped, scopedRoot, startScopedWatch := newTestCatalogWithWatch(t, "scoped-honest-root")
	scopedSetup := startScopedWatch().Begin()
	for i := range 6 {
		scopedSetup.Write(t, fmt.Sprintf("subA/f%02d.go", i), []byte("package suba\n"))
	}
	for i := range 200 {
		scopedSetup.Write(t, fmt.Sprintf("subB/u%03d.go", i), []byte("package subb\n"))
	}
	scopedSetup.Await(t)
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
	sGot := collectCompleteCandidates(t, t.Context(), sIt)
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
		writeFixture(t, startWatch(), "package p\n", "p1/sub/target.go", "p2/sub/target.go")
		waitIndex(t, c, root)
		waitCtx, waitDur := openCandidatesBudget(t)
		it, _, err := c.Trees.OpenPathCandidates(waitCtx, "p", root, waitDur, PathCandidateQuery{
			Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
			RequiredLiterals:      []string{"target.go"},
			LiteralsCaseSensitive: true,
			PageSize:              1,
		})
		testutil.FailErr(t, "open selective nested", err)
		t.Cleanup(func() { _ = it.Close() })
		requireCompleteCandidates(t, it)
		page1, err := it.NextPage(t.Context())
		testutil.FailErr(t, "selective page 1", err)
		if len(page1) != 1 || page1[0].Path != "p1/sub/target.go" {
			t.Fatalf("page 1=%+v want p1/sub/target.go", page1)
		}
		return c, root, it, page1[0]
	}

	t.Run("revoke_second_nested_parent_before_page2", func(t *testing.T) {
		_, root, it, p1 := setupSelective(t, "sel-revoke-p2")
		p2Dir := filepath.Join(root.Path, "p2")
		restore := revokeDirectoryAccess(t, it, p2Dir, "p2")
		if page2, err := it.NextPage(t.Context()); !errors.Is(err, ErrCoverageInvalidated) || len(page2) != 0 {
			t.Fatalf("expected ErrCoverageInvalidated and 0 stale rows, got page=%+v err=%v", page2, err)
		}
		if it.LastEmittedPath() != p1.Path {
			t.Fatalf("LastEmittedPath=%q want %q", it.LastEmittedPath(), p1.Path)
		}
		restore()
	})

	t.Run("injected_permission_refusal_before_page2", func(t *testing.T) {
		_, _, it, p1 := setupSelective(t, "sel-inject-perm-p2")
		target := filepath.FromSlash("p2")
		it.openDirHook = func(osRoot *os.Root, rel string) (*os.File, error) {
			if rel == target {
				return nil, os.ErrPermission
			}
			return osRoot.Open(rel)
		}
		if page2, err := it.NextPage(t.Context()); !errors.Is(err, ErrCoverageInvalidated) || len(page2) != 0 {
			t.Fatalf("expected ErrCoverageInvalidated and 0 stale rows on injected permission refusal, got page=%+v err=%v", page2, err)
		}
		if it.LastEmittedPath() != p1.Path {
			t.Fatalf("LastEmittedPath=%q want %q", it.LastEmittedPath(), p1.Path)
		}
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
		writeFixture(t, startWatch(), "package p1\n", "p1/a.go")
		waitIndex(t, c, root)
		waitCtx, waitDur := openCandidatesBudget(t)
		it, _, err := c.Trees.OpenPathCandidates(waitCtx, "p", root, waitDur, PathCandidateQuery{
			Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
			RequiredLiterals:      []string{"created_mid_probe.go"},
			LiteralsCaseSensitive: true,
			PageSize:              4,
		})
		testutil.FailErr(t, "open zero-hit probe", err)
		defer func() { _ = it.Close() }()
		requireCompleteCandidates(t, it)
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
		writeFixture(t, startWatch(), "package p\n", "a/01.go", "a/02.go", "b/01.go", "b/02.go", "c/01.go")
		waitIndex(t, c, root)
		waitCtx, waitDur := openCandidatesBudget(t)
		it, _, err := c.Trees.OpenPathCandidates(waitCtx, "p", root, waitDur, PathCandidateQuery{
			Scope:    FileScope{Audience: HumanAudience, IncludeHidden: true},
			PageSize: 2,
		})
		testutil.FailErr(t, "open barrier iterator", err)
		t.Cleanup(func() { _ = it.Close() })
		requireCompleteCandidates(t, it)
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
		_, root, it, emitted := setup(t, "barrier-chmod")
		// Page 1 emitted "." and "a", so DFS stack top is "a". Revoke "a" permissions
		// directly without calling InvalidateRoot to prove delivery-time access check.
		aDir := filepath.Join(root.Path, "a")
		restore := revokeDirectoryAccess(t, it, aDir, "a")
		if _, err := it.NextPage(t.Context()); !errors.Is(err, ErrCoverageInvalidated) {
			t.Fatalf("expected ErrCoverageInvalidated on permission revocation, got %v", err)
		}
		if it.LastEmittedPath() != emitted[len(emitted)-1].Path {
			t.Fatalf("LastEmittedPath=%q want %q", it.LastEmittedPath(), emitted[len(emitted)-1].Path)
		}
		restore()
	})
}

func TestPathCandidatesDisjointOrderedSequenceAcrossMutations(t *testing.T) {
	c, root, startWatch := newTestCatalogWithWatch(t, "union-root")
	rootPath := root.Path
	deliveries := startWatch()
	setup := deliveries.Begin()
	setup.Write(t, "src/main.go", []byte("package main\n"))
	setup.Write(t, "src/delete_me.go", []byte("package main\n"))
	setup.Write(t, "src/sub/util.go", []byte("package sub\n"))
	setup.Write(t, ".hidden/cfg.toml", []byte("k=1\n"))
	setup.Write(t, ".paintedwolf/rules.yaml", []byte("rules: []\n"))
	setup.Symlink(t, "main.go", "src/link_main.go")
	setup.Symlink(t, "sub", "src/link_sub")
	setup.Await(t)

	verifyExactOrderedDisjoint := func(stage string, scope FileScope, followSymlinks bool) {
		t.Helper()
		waitCtx, waitDur := openCandidatesBudget(t)
		it, _, err := c.Trees.OpenPathCandidates(waitCtx, "p", root, waitDur, PathCandidateQuery{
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
	mutations := deliveries.Begin()
	mutations.Write(t, "src/created.go", []byte("package src\n"))
	mutations.Rename(t, "src/sub/util.go", "src/sub/renamed.go")
	mutations.Remove(t, "src/delete_me.go")
	mutations.Await(t)
	c.InvalidateRoot(rootPath, "src", "src/sub")
	waitIndex(t, c, root)
	verifyExactOrderedDisjoint("mutated-human", humanAll, false)

	// Stage 3: unreadable directory (fault) on unix when not root.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		refusedDir := filepath.Join(rootPath, "locked")
		// FSEvents drops a write into a folder that becomes unreadable before
		// the write is reported, so the write is delivered before the chmod.
		filling := deliveries.Begin()
		filling.Write(t, "locked/inner.txt", []byte("secret"))
		filling.Await(t)
		locking := deliveries.Begin()
		locking.Chmod(t, "locked", 0o000)
		t.Cleanup(func() { _ = os.Chmod(refusedDir, 0o755) })
		locking.Await(t)
		c.InvalidateRoot(rootPath, ".", "locked")
		waitIndex(t, c, root)

		waitCtx, waitDur := openCandidatesBudget(t)
		it, _, err := c.Trees.OpenPathCandidates(waitCtx, "p", root, waitDur, PathCandidateQuery{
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
	setup := startWatch().Begin()
	setup.Write(t, "src/a.go", []byte("package src\n"))
	setup.Symlink(t, "a.go", "src/link.go")
	setup.Await(t)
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

func TestPathCandidatesZeroNewFullPassesAndSeparateTelemetry(t *testing.T) {
	c, root := indexFixture(t)
	// Walk counters are process-wide; an ID per fixture keeps repeated runs separate.
	root.ID = "cand-telemetry-" + filepath.Base(filepath.Dir(root.Path))
	// The files are delivered before the catalog first opens the root, so its
	// first walk sees every epoch they advanced and nothing arrives later.
	deliveries := repochangetest.RecordDeliveries(t, root.Path)
	repochangetest.Watch(t, root.Path)
	testutil.WaitFor(t, "watcher coverage complete", func() bool {
		cov := repochange.Coverage(root.Path)
		return cov.Watching && cov.Complete && !cov.Faulted
	})
	repochangetest.SettleWatch(t, root.Path)
	setup := deliveries.Begin()
	setup.Write(t, "src/a.go", []byte("package src\n"))
	setup.Write(t, "src/b.go", []byte("package src\n"))
	setup.Await(t)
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
	waitCtx, waitDur := openCandidatesBudget(t)
	it, _, err := c.Trees.OpenPathCandidates(waitCtx, "p", root, waitDur, PathCandidateQuery{
		Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
		RequiredLiterals:      []string{".go"},
		LiteralsCaseSensitive: true,
	})
	testutil.FailErr(t, "warm open candidates", err)
	got := collectCompleteCandidates(t, t.Context(), it)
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
	itUnrep, _, err := c.Trees.OpenPathCandidates(waitCtx, "p", root, waitDur, PathCandidateQuery{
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
	setup := startWatch().Begin()
	for i := range 30 {
		setup.Write(t, path.Join("pkg", "file_"+string(rune('a'+i%26))+".go"), []byte("package pkg\n"))
	}
	setup.Await(t)
	waitIndex(t, c, root)

	// Cancellation mid-iteration returns context.Canceled.
	waitCtx, waitDur := openCandidatesBudget(t)
	ctx, cancel := context.WithCancel(waitCtx)
	it, _, err := c.Trees.OpenPathCandidates(ctx, "p", root, waitDur, PathCandidateQuery{
		Scope:    FileScope{Audience: HumanAudience, IncludeHidden: true},
		PageSize: 2,
	})
	testutil.FailErr(t, "open cancellable", err)
	requireCompleteCandidates(t, it)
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
				waitCtx, waitDur := openCandidatesBudget(t)
				rIt, _, openErr := c.Trees.OpenPathCandidates(waitCtx, "p", root, waitDur, q)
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

func TestPathCandidatesSubtreeEntryCountAndBetween(t *testing.T) {
	c, root, startWatch := newTestCatalogWithWatch(t, "subtree-count")
	setup := startWatch().Begin()
	setup.Write(t, "a.go", []byte("package a\n"))
	setup.Write(t, "a-b/x.go", []byte("package ab\n"))
	setup.Write(t, "b/sub/y.go", []byte("package sub\n"))
	setup.Write(t, "b/sub/z.go", []byte("package sub\n"))
	setup.Write(t, "c/w.go", []byte("package c\n"))
	setup.Await(t)

	reader := waitIndex(t, c, root)
	defer func() { _ = reader.Close() }()

	// Full root count: a.go, a-b, a-b/x.go, b, b/sub, b/sub/y.go, b/sub/z.go, c, c/w.go = 9.
	it, err := reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:         FileScope{Audience: HumanAudience, IncludeHidden: true},
		SubtreePrefix: ".",
	})
	testutil.FailErr(t, "open root", err)
	total, measured, err := it.SubtreeEntryCount(t.Context())
	testutil.FailErr(t, "count root", err)
	if !measured || total != 9 {
		t.Fatalf("root SubtreeEntryCount = (%d, %v), want (9, true)", total, measured)
	}
	// Before b/sub: a.go, a-b, a-b/x.go, b (strict ancestor), plus direct children of "." (c) = 5.
	beforeSub, err := it.SubtreeEntryCountBetween(t.Context(), ".", "b/sub")
	testutil.FailErr(t, "between . and b/sub", err)
	if beforeSub != 5 {
		t.Fatalf("SubtreeEntryCountBetween(., b/sub) = %d, want 5", beforeSub)
	}
	// Between b/sub and c: b/sub/y.go, b/sub/z.go = 2 (b/sub itself is excluded as after).
	betweenSubC, err := it.SubtreeEntryCountBetween(t.Context(), "b/sub", "c")
	testutil.FailErr(t, "between b/sub and c", err)
	if betweenSubC != 2 {
		t.Fatalf("SubtreeEntryCountBetween(b/sub, c) = %d, want 2", betweenSubC)
	}
	testutil.FailErr(t, "close root it", it.Close())

	// Subtree + MaxDepth=2 under "b": b/sub, b/sub/y.go, b/sub/z.go (depth 2 and 3 -> depth<=2 is 1).
	subIt, err := reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
		Scope:         FileScope{Audience: HumanAudience, IncludeHidden: true},
		SubtreePrefix: "b",
		HasMaxDepth:   true,
		MaxDepth:      2,
	})
	testutil.FailErr(t, "open sub", err)
	subCount, subMeasured, err := subIt.SubtreeEntryCount(t.Context())
	testutil.FailErr(t, "count sub", err)
	if !subMeasured || subCount != 1 {
		t.Fatalf("sub MaxDepth=2 SubtreeEntryCount = (%d, %v), want (1, true)", subCount, subMeasured)
	}
	testutil.FailErr(t, "close sub it", subIt.Close())
}

func TestPathCandidatesSubtreeEntryCountMultibyteAndBoundedFrontiers(t *testing.T) {
	t.Run("multibyte_parent_order_and_siblings", func(t *testing.T) {
		c, root, startWatch := newTestCatalogWithWatch(t, "subtree-multibyte")
		c.SetScopes(testScopes{plane: sourcescope.Plane{BoundaryDirectories: []string{"m"}}})
		setup := startWatch().Begin()
		setup.Write(t, "a.go", []byte("package a\n"))
		setup.Write(t, "z_before/f.go", []byte("package z\n"))
		setup.Write(t, "é/a/deep.go", []byte("package ea\n"))
		setup.Write(t, "é/m/lazy.js", []byte("lazy\n"))
		setup.Write(t, "é/z/child.go", []byte("package ez\n"))
		setup.Write(t, "é/z/nested/leaf.go", []byte("package ez\n"))
		setup.Write(t, "Ω_after/later.go", []byte("package omega\n"))
		setup.Await(t)

		reader := waitIndex(t, c, root)
		defer func() { _ = reader.Close() }()

		it, err := reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
			Scope:         FileScope{Audience: HumanAudience, IncludeHidden: true},
			SubtreePrefix: ".",
		})
		testutil.FailErr(t, "open multibyte", err)
		defer func() { _ = it.Close() }()

		// Indexed entries outside é/m:
		//   a.go, z_before, z_before/f.go (0x7a < 0xc3, before é in byte order),
		//   é, é/a, é/a/deep.go, é/z, é/z/child.go, é/z/nested, é/z/nested/leaf.go,
		//   Ω_after, Ω_after/later.go (0xce > 0xc3, genuinely after é in byte order) = 12.
		total, measured, err := it.SubtreeEntryCount(t.Context())
		testutil.FailErr(t, "count multibyte", err)
		if !measured || total != 12 {
			t.Fatalf("multibyte SubtreeEntryCount = (%d, %v), want (12, true)", total, measured)
		}
		// Compute the exact ordinary pre-order DFS count before entering é/m
		// directly from CompareTraversalOrder and ancestor-sibling rules:
		// charged before é/m = a.go, z_before, z_before/f.go, é, é/a, é/a/deep.go,
		// é/z, Ω_after (8); uncharged = é/z/child.go, é/z/nested, é/z/nested/leaf.go,
		// Ω_after/later.go (4).
		var wantBeforeM int64
		for _, cand := range collectCompleteCandidates(t, t.Context(), it) {
			if cand.Path == "." || cand.Path == "é/m" {
				continue
			}
			if CompareTraversalOrder(cand.Path, "é/m") < 0 || cand.Parent == "." || cand.Parent == "é" {
				wantBeforeM++
			}
		}
		if wantBeforeM != 8 {
			t.Fatalf("reference ordinary count before é/m = %d, want 8", wantBeforeM)
		}
		beforeM, err := it.SubtreeEntryCountBetween(t.Context(), ".", "é/m")
		testutil.FailErr(t, "between . and é/m", err)
		if beforeM != wantBeforeM {
			t.Fatalf("SubtreeEntryCountBetween(., é/m) = %d, want %d (must exclude é/z/* and Ω_after/later.go)", beforeM, wantBeforeM)
		}
		if scans := it.Stats().SubtreeCountQueries; scans != 2 {
			t.Fatalf("SubtreeCountQueries = %d, want 2 (1 total + 1 between)", scans)
		}
	})

	t.Run("many_lazy_boundaries_decline_before_count_scan", func(t *testing.T) {
		c, root, startWatch := newTestCatalogWithWatch(t, "subtree-many-frontiers")
		c.SetScopes(testScopes{plane: sourcescope.Plane{BoundaryDirectories: []string{"vendor"}}})
		setup := startWatch().Begin()
		for i := range maxCountedFrontiers + 4 {
			setup.Write(t, fmt.Sprintf("pkg_%02d/vendor/dep.js", i), []byte("dep\n"))
		}
		setup.Await(t)

		reader := waitIndex(t, c, root)
		defer func() { _ = reader.Close() }()

		it, err := reader.OpenPathCandidates(t.Context(), PathCandidateQuery{
			Scope:         FileScope{Audience: HumanAudience, IncludeHidden: true},
			SubtreePrefix: ".",
		})
		testutil.FailErr(t, "open many frontiers", err)
		defer func() { _ = it.Close() }()

		if len(it.Frontier()) <= maxCountedFrontiers {
			t.Fatalf("expected > %d lazy frontiers, got %d", maxCountedFrontiers, len(it.Frontier()))
		}
		_, measured, err := it.SubtreeEntryCount(t.Context())
		testutil.FailErr(t, "count many frontiers", err)
		if measured {
			t.Fatalf("expected measured=false when frontiers (%d) > maxCountedFrontiers (%d)", len(it.Frontier()), maxCountedFrontiers)
		}
		if scans := it.Stats().SubtreeCountQueries; scans != 0 {
			t.Fatalf("expected 0 count queries when declining above frontier bound, got %d", scans)
		}
		if _, err := it.SubtreeEntryCountBetween(t.Context(), ".", "pkg_00/vendor"); err == nil {
			t.Fatal("expected SubtreeEntryCountBetween to reject frontier count above maxCountedFrontiers")
		}
	})
}
